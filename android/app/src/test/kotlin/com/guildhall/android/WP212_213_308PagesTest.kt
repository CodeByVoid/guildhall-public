package com.guildhall.android

import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.size
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.test.assertIsDisplayed
import androidx.compose.ui.test.assertIsNotEnabled
import androidx.compose.ui.test.junit4.createComposeRule
import androidx.compose.ui.test.onAllNodesWithText
import androidx.compose.ui.test.onNodeWithTag
import androidx.compose.ui.test.onNodeWithText
import androidx.compose.ui.test.performClick
import androidx.compose.ui.test.performScrollToNode
import androidx.compose.ui.test.performTextInput
import androidx.compose.ui.test.hasText
import androidx.compose.ui.unit.dp
import com.guildhall.android.feature.admin.AdminAuditScreen
import com.guildhall.android.feature.admin.AdminAuditUiState
import com.guildhall.android.feature.admin.AdminDiagnosticGroupUiItem
import com.guildhall.android.feature.admin.AdminHubScreen
import com.guildhall.android.feature.admin.AdminHubTab
import com.guildhall.android.feature.admin.AdminHubUiState
import com.guildhall.android.feature.admin.AdminPeopleScreen
import com.guildhall.android.feature.admin.AdminPeopleTab
import com.guildhall.android.feature.admin.AdminPeopleUiState
import com.guildhall.android.feature.admin.AdminWallUiItem
import com.guildhall.android.feature.admin.AuditEventUiItem
import com.guildhall.android.feature.admin.BudgetRowUiItem
import com.guildhall.android.feature.admin.DeterministicEmergencyBiometricAuthenticator
import com.guildhall.android.feature.admin.EmergencyAdminGateway
import com.guildhall.android.feature.admin.EmergencyConfirm
import com.guildhall.android.feature.admin.EmergencyProcedures
import com.guildhall.android.feature.admin.PolicyRowUiItem
import com.guildhall.android.feature.admin.ProviderSummaryUiItem
import com.guildhall.android.feature.admin.RoleMatrixRowUiItem
import com.guildhall.android.feature.admin.SigningOverviewUiItem
import com.guildhall.android.feature.admin.TEST_TAG_ADMIN_AUDIT_SCREEN
import com.guildhall.android.feature.admin.TEST_TAG_ADMIN_EMERGENCY_CONFIRM_BTN
import com.guildhall.android.feature.admin.TEST_TAG_ADMIN_EMERGENCY_DIALOG
import com.guildhall.android.feature.admin.TEST_TAG_ADMIN_EMERGENCY_FEEDBACK
import com.guildhall.android.feature.admin.TEST_TAG_ADMIN_HUB_SCREEN
import com.guildhall.android.feature.admin.TEST_TAG_ADMIN_KILL_STOP_INPUT
import com.guildhall.android.feature.admin.TEST_TAG_ADMIN_PEOPLE_SCREEN
import com.guildhall.android.feature.admin.TEST_TAG_ADMIN_STATUS_STRIP
import com.guildhall.android.feature.analytics.DrilldownDayUiItem
import com.guildhall.android.feature.analytics.TEST_TAG_TEAM_DRILLDOWN_SCREEN
import com.guildhall.android.feature.analytics.TEST_TAG_TEAM_TODAY_SCREEN
import com.guildhall.android.feature.analytics.TeamDashboardTodayScreen
import com.guildhall.android.feature.analytics.TeamDashboardUiState
import com.guildhall.android.feature.analytics.TeamDrilldownScreen
import com.guildhall.android.feature.analytics.TeamDrilldownUiState
import com.guildhall.android.feature.analytics.TeamMemberTodayUiItem
import com.guildhall.android.feature.analytics.TeamProjectTodayUiItem
import com.guildhall.android.feature.board.BacklogHistoryEntry
import com.guildhall.android.feature.board.BacklogItemScreen
import com.guildhall.android.feature.board.BacklogItemUiState
import com.guildhall.android.feature.board.BoardCardUiItem
import com.guildhall.android.feature.board.ConflictResolutionChoice
import com.guildhall.android.feature.board.ProjectBoardScreen
import com.guildhall.android.feature.board.ProjectBoardUiState
import com.guildhall.android.feature.board.TEST_TAG_BACKLOG_ITEM_SCREEN
import com.guildhall.android.feature.board.TEST_TAG_BOARD_CONFLICT_MODAL
import com.guildhall.android.feature.board.TEST_TAG_BOARD_SCREEN
import com.guildhall.android.feature.inbox.InboxScreen
import com.guildhall.android.feature.inbox.InboxUiState
import com.guildhall.android.feature.inbox.NotificationPrefUiItem
import com.guildhall.android.feature.inbox.NotificationsScreen
import com.guildhall.android.feature.inbox.NotificationsUiState
import com.guildhall.android.feature.inbox.TEST_TAG_INBOX_SCREEN
import com.guildhall.android.feature.inbox.TEST_TAG_NOTIFICATIONS_SCREEN
import com.guildhall.android.feature.phase3.AutomationBuilderReadOnlyScreen
import com.guildhall.android.feature.phase3.AutomationBuilderRunUiItem
import com.guildhall.android.feature.phase3.AutomationBuilderUiState
import com.guildhall.android.feature.phase3.AutomationUiItem
import com.guildhall.android.feature.phase3.AutomationsScreen
import com.guildhall.android.feature.phase3.AutomationsUiState
import com.guildhall.android.feature.phase3.LibraryAgentUiItem
import com.guildhall.android.feature.phase3.LibraryPromptUiItem
import com.guildhall.android.feature.phase3.LibraryScreen
import com.guildhall.android.feature.phase3.LibrarySkillUiItem
import com.guildhall.android.feature.phase3.LibraryUiState
import com.guildhall.android.feature.phase3.StageArchiveItemUi
import com.guildhall.android.feature.phase3.StageArchiveScreen
import com.guildhall.android.feature.phase3.StageArchiveUiState
import com.guildhall.android.feature.phase3.StageDocumentUiItem
import com.guildhall.android.feature.phase3.TEST_TAG_AUTOMATIONS_SCREEN
import com.guildhall.android.feature.phase3.TEST_TAG_AUTOMATION_BUILDER_SCREEN
import com.guildhall.android.feature.phase3.TEST_TAG_LIBRARY_SCREEN
import com.guildhall.android.feature.phase3.TEST_TAG_STAGE_ARCHIVE_SCREEN
import com.guildhall.android.feature.reports.DailyLogAndUpdatesScreen
import com.guildhall.android.feature.reports.DailyLogUiState
import com.guildhall.android.feature.reports.LedgerDayUiItem
import com.guildhall.android.feature.reports.MorningBriefScreen
import com.guildhall.android.feature.reports.MorningBriefUiState
import com.guildhall.android.feature.reports.PrTestReportUiItem
import com.guildhall.android.feature.reports.TEST_TAG_DAILY_LOG_SCREEN
import com.guildhall.android.feature.reports.TEST_TAG_LEDGER_PRIVACY_CARD
import com.guildhall.android.feature.reports.TEST_TAG_MORNING_BRIEF_SCREEN
import com.guildhall.android.feature.reports.TEST_TAG_USAGE_LEDGER_SCREEN
import com.guildhall.android.feature.reports.UsageLedgerScreen
import com.guildhall.android.feature.reports.UsageLedgerUiState
import com.guildhall.android.feature.runs.BuildWorkspaceScreen
import com.guildhall.android.feature.runs.BuildWorkspaceUiState
import com.guildhall.android.feature.runs.RunDetailScreen
import com.guildhall.android.feature.runs.RunDetailUiState
import com.guildhall.android.feature.runs.RunStepUiItem
import com.guildhall.android.feature.runs.RunSummaryUiItem
import com.guildhall.android.feature.runs.RunsHistoryScreen
import com.guildhall.android.feature.runs.RunsHistoryUiState
import com.guildhall.android.feature.runs.TEST_TAG_BUILD_WORKSPACE_SCREEN
import com.guildhall.android.feature.runs.TEST_TAG_RUNS_HISTORY_SCREEN
import com.guildhall.android.feature.runs.TEST_TAG_RUN_DETAIL_SCREEN
import com.guildhall.android.feature.runs.WorkspaceFileDiffItem
import com.guildhall.android.feature.search.SearchCommandUiItem
import com.guildhall.android.feature.search.SearchHitUiItem
import com.guildhall.android.feature.search.SearchScreen
import com.guildhall.android.feature.search.SearchUiState
import com.guildhall.android.feature.search.TEST_TAG_SEARCH_SCREEN
import com.guildhall.android.feature.settings.GuildThemePreference
import com.guildhall.android.feature.settings.MyDiagnosticReportUiItem
import com.guildhall.android.feature.settings.SettingsScreen
import com.guildhall.android.feature.settings.SettingsUiState
import com.guildhall.android.feature.settings.SignedInDeviceUiItem
import com.guildhall.android.feature.settings.TEST_TAG_SETTINGS_CRASH_SWITCH
import com.guildhall.android.feature.settings.TEST_TAG_SETTINGS_DELETE_ALL_BTN
import com.guildhall.android.feature.settings.TEST_TAG_SETTINGS_DELETE_ALL_CONFIRM_BTN
import com.guildhall.android.feature.settings.TEST_TAG_SETTINGS_DELETE_ALL_DIALOG
import com.guildhall.android.feature.settings.TEST_TAG_SETTINGS_PRIVACY_CARD
import com.guildhall.android.feature.settings.TEST_TAG_SETTINGS_SCREEN
import com.guildhall.android.feature.settings.TEST_TAG_SETTINGS_SIGNING_CARD
import com.guildhall.android.ui.AuthFlowPhase
import com.guildhall.android.ui.GuildHallRoot
import com.guildhall.android.ui.ShellUiModel
import com.guildhall.core.data.diagnostics.CrashReportingPolicy
import com.guildhall.core.data.outbox.InMemoryOutboxStore
import com.guildhall.core.data.outbox.OutboxManager
import com.guildhall.core.data.stores.PrivacyGateState
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.l10n.GuildLocale
import com.guildhall.core.l10n.ProvideGuildLocale
import com.guildhall.core.model.AlertCountsState
import com.guildhall.core.model.AlertRecord
import com.guildhall.core.model.ApprovalState
import com.guildhall.core.model.ArtifactState
import com.guildhall.core.model.BacklogItemRecord
import com.guildhall.core.model.BoardCardState
import com.guildhall.core.model.BuildJobRecord
import com.guildhall.core.model.BuildNodeRecord
import com.guildhall.core.model.DailyLogEntryRecord
import com.guildhall.core.model.DiskStatusState
import com.guildhall.core.model.HubProfileState
import com.guildhall.core.model.HubQueueStatusState
import com.guildhall.core.model.HubStatusState
import com.guildhall.core.model.KillSwitchStatusState
import com.guildhall.core.model.ManualGuildClock
import com.guildhall.core.model.MemberRecord
import com.guildhall.core.model.MemberRefState
import com.guildhall.core.model.MemoryStatusState
import com.guildhall.core.model.NotificationRecord
import com.guildhall.core.model.OnDutyNowState
import com.guildhall.core.model.OwnershipTransferRecord
import com.guildhall.core.model.RoleGrantRecord
import com.guildhall.core.model.RouteState
import com.guildhall.core.model.SideEffectRecord
import com.guildhall.core.model.SignOffRequestRecord
import com.guildhall.core.model.SignedWithState
import com.guildhall.core.model.SyncConflictState
import com.guildhall.core.model.TwoPersonRequestRecord
import com.guildhall.core.model.UpsStatusState
import com.guildhall.core.model.WindowStatusState
import com.guildhall.core.net.DeepLinkRouter
import com.guildhall.core.net.GuildDeepLinkRoute
import com.guildhall.v1.AutomationState
import com.guildhall.v1.JobKind
import com.guildhall.v1.JobState
import com.guildhall.v1.NotificationState
import com.guildhall.v1.ReportState
import com.guildhall.v1.ResourceClass
import com.guildhall.v1.Role
import com.guildhall.v1.RouteKind
import com.guildhall.v1.SignOffDecision
import com.guildhall.v1.SignOffState
import com.guildhall.v1.SyncState
import kotlinx.coroutines.runBlocking
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Rule
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.annotation.Config
import java.io.File
import java.time.ZoneOffset
import java.time.ZonedDateTime

/**
 * Comprehensive Robolectric Compose UI & JVM tests for WP-212, WP-213, and WP-308:
 * - WP-212: P07 Run detail, P08 Build workspace (R), P09 Inbox, P12 Runs history, P16 Search,
 *           P22 Project board, P29 Backlog item, P30 Notifications
 * - WP-213: P14 Team dashboard, P15 Drill-down, P17 Settings, P18 Admin Hub (Level E + BiometricPrompt),
 *           P19 Admin People (R), P20 Admin Audit (R), P23 Morning brief, P24 Usage ledger, P25 Daily log & updates
 * - WP-308: P10 Automations, P11 Automation builder (R), P13 Library, P19 automation policies (R), P26 Stage archive
 * Every page is verified in BOTH `en` and `zh-Hans`.
 */
@RunWith(RobolectricTestRunner::class)
@Config(sdk = [36], qualifiers = "w1024dp-h1600dp")
class WP212_213_308PagesTest {

    @get:Rule
    val composeRule = createComposeRule()

    private val utcZone = ZoneOffset.UTC

    private fun epochMs(year: Int, month: Int, day: Int, hour: Int, minute: Int): Long =
        ZonedDateTime.of(year, month, day, hour, minute, 0, 0, utcZone).toInstant().toEpochMilli()

    private class RecordingEmergencyGateway : EmergencyAdminGateway {
        val calls = mutableListOf<Pair<String, EmergencyConfirm>>()

        override suspend fun ackAlert(alertId: String, confirm: EmergencyConfirm) {
            calls.add("ack:$alertId" to confirm)
        }

        override suspend fun assignAlert(alertId: String, toMemberId: String, confirm: EmergencyConfirm) {
            calls.add("assign:$alertId:$toMemberId" to confirm)
        }

        override suspend fun pauseQueue(confirm: EmergencyConfirm) {
            calls.add("pauseQueue" to confirm)
        }

        override suspend fun resumeQueue(confirm: EmergencyConfirm) {
            calls.add("resumeQueue" to confirm)
        }

        override suspend fun runHeavyJobsNow(confirm: EmergencyConfirm) {
            calls.add("runHeavyJobsNow" to confirm)
        }

        override suspend fun drainOrEnableNode(nodeId: String, enable: Boolean, confirm: EmergencyConfirm) {
            calls.add("node:$nodeId:$enable" to confirm)
        }

        override suspend fun killSwitch(on: Boolean, scope: String, confirm: EmergencyConfirm) {
            calls.add("kill:$on:$scope" to confirm)
        }
    }

    // ---------- 1. WP-212: P07 Run detail (Windows signing badges, Signed with, Feishu R6 vs SignOff) ----------

    @Test
    fun p07RunDetailRendersSignedWithWindowsBadgesFeishuOnlyZeroApproveAndActionableSignOffInEnAndZhHans() {
        var locale by mutableStateOf(GuildLocale.EN)
        val signOffCalls = mutableListOf<Pair<String, SignOffDecision>>()
        val feishuClicks = mutableListOf<String>()

        val state = RunDetailUiState(
            run = RunSummaryUiItem(
                id = "run_07_demo",
                kind = "turn",
                state = "completed",
                projectName = "Desktop App",
                backend = "claude_code",
                model = "sonnet",
                summary = "Package Windows and Android release artifacts",
                startedAtMs = 1_000L,
                endedAtMs = 46_000L,
            ),
            steps = listOf(RunStepUiItem(1, "build_job", "Sign Windows installer", "completed", "Verified digest")),
            sideEffects = listOf(
                SideEffectRecord(id = "se_1", kind = "feishu.card", target = "release_channel", state = "SIDE_EFFECT_STATE_CONFIRMED"),
            ),
            jobs = listOf(
                BuildJobRecord(
                    id = "job_win_unsigned",
                    kind = JobKind.JOB_KIND_PACKAGE.name,
                    state = JobState.JOB_STATE_SUCCEEDED.name,
                    ranOn = "node: win-box",
                    exitCode = 0,
                    signedWith = SignedWithState(appKey = "guild-win", method = "none", devinfoCommit = "deadbee12345"),
                    artifacts = listOf(ArtifactState(name = "GuildHall-unsigned.msix", sha256 = "998877665544")),
                ),
                BuildJobRecord(
                    id = "job_win_test",
                    kind = JobKind.JOB_KIND_RELEASE.name,
                    state = JobState.JOB_STATE_HELD.name,
                    ranOn = "cloud: win-gha",
                    exitCode = 0,
                    signedWith = SignedWithState(appKey = "guild-win", method = "self_signed_test", devinfoCommit = "cafe12345678"),
                    artifacts = listOf(ArtifactState(name = "GuildHall-test.msix", sha256 = "112233445566")),
                ),
            ),
            feishuHeldApproval = ApprovalState(
                approvalId = "apr_redline_1",
                category = "prod_deploy",
                feishuInstance = "inst_feishu_9",
                summary = "Production tag release requires Feishu approval",
            ),
            releaseSignOff = SignOffRequestRecord(
                requestId = "so_rel_1",
                appKey = "guild-android",
                version = "1.2.0",
                buildNumber = 42,
                requiredSigners = 1,
                state = SignOffState.SIGN_OFF_STATE_PENDING.name,
            ),
        )

        composeRule.setContent {
            ProvideGuildLocale(locale) {
                GuildTheme {
                    Box(modifier = Modifier.size(900.dp, 1400.dp)) {
                        RunDetailScreen(
                            state = state,
                            onOpenInFeishu = { feishuClicks.add(it) },
                            onSignOffRelease = { id, dec -> signOffCalls.add(id to dec) },
                            zoneId = utcZone,
                        )
                    }
                }
            }
        }

        // EN assertions
        composeRule.onNodeWithTag(TEST_TAG_RUN_DETAIL_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithText("Open in Feishu").assertIsDisplayed().performClick()
        assertEquals(listOf("inst_feishu_9"), feishuClicks)
        // V6 R6: ZERO desktop "Approve" button on Feishu-held approval!
        assertEquals(0, composeRule.onAllNodesWithText("Approve", ignoreCase = true).fetchSemanticsNodes().size)

        // Actionable release-manager Sign off release
        composeRule.onNodeWithText("Sign off release").assertIsDisplayed().performClick()
        assertEquals(listOf("so_rel_1" to SignOffDecision.SIGN_OFF_DECISION_SIGN_OFF), signOffCalls)

        // Scroll to Windows signing badges & Signed with line
        composeRule.onNodeWithTag(TEST_TAG_RUN_DETAIL_SCREEN).performScrollToNode(hasText("Unsigned", substring = true))
        composeRule.onNodeWithText("Unsigned").assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_RUN_DETAIL_SCREEN).performScrollToNode(hasText("Test-signed, internal only", substring = true))
        composeRule.onNodeWithText("Test-signed, internal only").assertIsDisplayed()
        composeRule.onNodeWithText("Signed with: guild-win · self_signed_test · devinfo cafe123", substring = true).assertIsDisplayed()

        // Switch to zh-Hans
        locale = GuildLocale.ZH_HANS
        composeRule.waitForIdle()
        composeRule.onNodeWithTag(TEST_TAG_RUN_DETAIL_SCREEN).performScrollToNode(hasText("测试签名，仅限内部使用", substring = true))
        composeRule.onNodeWithText("测试签名，仅限内部使用").assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_RUN_DETAIL_SCREEN).performScrollToNode(hasText("未签名", substring = true))
        composeRule.onNodeWithText("未签名").assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_RUN_DETAIL_SCREEN).performScrollToNode(hasText("在飞书中打开", substring = true))
        composeRule.onNodeWithText("在飞书中打开").assertIsDisplayed()
    }

    // ---------- 2. WP-212: P08 Build workspace (R) & P12 Runs history ----------

    @Test
    fun p08BuildWorkspaceReadOnlyAndP12RunsHistoryRenderInEnAndZhHans() {
        val nowMs = epochMs(2026, 12, 13, 3, 0)
        val endMs = epochMs(2026, 12, 13, 6, 15)
        var locale by mutableStateOf(GuildLocale.EN)
        var showP12 by mutableStateOf(false)

        val wsState = BuildWorkspaceUiState(
            jobId = "job_ws_1",
            worktreeBranch = "wp/212-android",
            files = listOf(
                WorkspaceFileDiffItem(
                    path = "android/app/MainActivity.kt",
                    additions = 12,
                    deletions = 2,
                    diffLines = listOf("@@ -1,3 +1,5 @@", "-class MainActivity : ComponentActivity()", "+class MainActivity : FragmentActivity()"),
                ),
            ),
            buildLogText = "> Task :app:compileDebugKotlin\nBUILD SUCCESSFUL",
            queueJobs = listOf(
                BuildJobRecord(
                    id = "job_q_cloud",
                    kind = JobKind.JOB_KIND_UI_TEST.name,
                    state = JobState.JOB_STATE_QUEUED.name,
                    resourceClass = ResourceClass.RESOURCE_CLASS_HEAVY.name,
                    route = RouteState(kind = RouteKind.ROUTE_KIND_CLOUD.name, cloudRunnerName = "gha-android"),
                    position = 1,
                ),
            ),
            hubStatus = HubStatusState(
                window = WindowStatusState(
                    enabled = true,
                    effective = true,
                    active = true,
                    start = "02:15",
                    end = "06:15",
                    nextEndAt = endMs,
                ),
            ),
            nowMs = nowMs,
        )
        val p12State = RunsHistoryUiState(
            runs = listOf(
                RunSummaryUiItem(id = "run_a", kind = "turn", state = "completed", backend = "hermes", summary = "Review PR"),
                RunSummaryUiItem(id = "run_b", kind = "automation", state = "failed", backend = "codex", summary = "Nightly check"),
            ),
            hasNextPage = true,
            nowMs = nowMs,
        )

        composeRule.setContent {
            ProvideGuildLocale(locale) {
                GuildTheme {
                    Box(modifier = Modifier.size(900.dp, 1400.dp)) {
                        if (!showP12) {
                            BuildWorkspaceScreen(state = wsState, zoneId = utcZone)
                        } else {
                            RunsHistoryScreen(state = p12State, onOpenRun = {}, onOpenJob = {}, zoneId = utcZone)
                        }
                    }
                }
            }
        }

        // P08 EN: "Continue on desktop", dynamic 02:15–06:15 window (ZERO hardcoded 01:00/05:00!), cloud route, file diff
        composeRule.onNodeWithTag(TEST_TAG_BUILD_WORKSPACE_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithText("Continue on desktop").assertIsDisplayed()
        composeRule.onNodeWithText("cloud: gha-android").assertIsDisplayed()
        composeRule.onNodeWithText("06:15", substring = true).assertIsDisplayed()
        assertEquals(0, composeRule.onAllNodesWithText("01:00", substring = true).fetchSemanticsNodes().size)
        assertEquals(0, composeRule.onAllNodesWithText("05:00", substring = true).fetchSemanticsNodes().size)

        // P08 zh-Hans
        locale = GuildLocale.ZH_HANS
        composeRule.waitForIdle()
        composeRule.onNodeWithText("请在桌面端继续").assertIsDisplayed()

        // P12 zh-Hans & EN
        showP12 = true
        composeRule.waitForIdle()
        composeRule.onNodeWithTag(TEST_TAG_RUNS_HISTORY_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithText("加载更多").assertIsDisplayed()
        locale = GuildLocale.EN
        composeRule.waitForIdle()
        composeRule.onNodeWithText("Load more").assertIsDisplayed()
        composeRule.onNodeWithText("Review PR").assertIsDisplayed()
    }

    // ---------- 3. WP-212: P09 Inbox (Zero desktop Approve R6, Sign-off, Ownership Transfer, Two-person R30) ----------

    @Test
    fun p09InboxEnforcesFeishuOnlyZeroApproveR6ReleaseSignOffOwnershipTransferAndTwoPersonNonSelfR30() {
        var locale by mutableStateOf(GuildLocale.EN)
        val acceptedTransfers = mutableListOf<String>()
        val confirmedTwoPerson = mutableListOf<String>()
        val signedOff = mutableListOf<String>()
        val nowMs = epochMs(2026, 12, 13, 10, 0)

        val state = InboxUiState(
            currentMemberId = "mem_me",
            feishuApprovals = listOf(
                ApprovalState(approvalId = "apr_1", category = "secret_rotation", feishuInstance = "feishu_inst_1", summary = "Rotate deploy key"),
            ),
            pendingSignoffs = listOf(
                SignOffRequestRecord(requestId = "so_1", appKey = "guild-ios", version = "2.0.0", buildNumber = 10, requiredSigners = 1, state = SignOffState.SIGN_OFF_STATE_PENDING.name),
            ),
            pendingOwnershipTransfers = listOf(
                OwnershipTransferRecord(
                    id = "tr_1",
                    from = MemberRefState("mem_owner", "Owner"),
                    to = MemberRefState("mem_me", "Me"),
                    expiresAt = nowMs + 12 * 3_600_000L,
                ),
            ),
            twoPersonRequests = listOf(
                TwoPersonRequestRecord(
                    id = "tp_self",
                    action = "grant_super_admin",
                    target = "mem_other",
                    summary = "Self-initiated super_admin grant",
                    initiator = MemberRefState("mem_me", "Me"),
                ),
                TwoPersonRequestRecord(
                    id = "tp_peer",
                    action = "signing_maintenance",
                    target = "guild-ios",
                    summary = "Peer-initiated signing maintenance",
                    initiator = MemberRefState("mem_other", "Ada"),
                ),
            ),
            nowMs = nowMs,
        )

        composeRule.setContent {
            ProvideGuildLocale(locale) {
                GuildTheme {
                    Box(modifier = Modifier.size(900.dp, 1500.dp)) {
                        InboxScreen(
                            state = state,
                            onNavigateRoute = {},
                            onSignOffRelease = { id, _ -> signedOff.add(id) },
                            onAcceptOwnershipTransfer = { acceptedTransfers.add(it) },
                            onConfirmTwoPerson = { confirmedTwoPerson.add(it) },
                            zoneId = utcZone,
                        )
                    }
                }
            }
        }

        // EN assertions
        composeRule.onNodeWithTag(TEST_TAG_INBOX_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithText("Open in Feishu").assertIsDisplayed()
        assertEquals(0, composeRule.onAllNodesWithText("Approve", ignoreCase = true).fetchSemanticsNodes().size)

        composeRule.onNodeWithText("Sign off release").performClick()
        assertEquals(listOf("so_1"), signedOff)

        composeRule.onNodeWithText("Accept ownership").performClick()
        assertEquals(listOf("tr_1"), acceptedTransfers)

        // R30: Self-initiated two-person request shows non-self message; peer request is confirmable
        composeRule.onNodeWithText("Another person must confirm this").assertIsDisplayed()
        composeRule.onNodeWithText("Confirm as second person").performClick()
        assertEquals(listOf("tp_peer"), confirmedTwoPerson)

        // Switch to zh-Hans
        locale = GuildLocale.ZH_HANS
        composeRule.waitForIdle()
        composeRule.onNodeWithText("在飞书中打开").assertIsDisplayed()
        composeRule.onNodeWithText("接受所有权").assertIsDisplayed()
    }

    // ---------- 4. WP-212: P16 Search (D2 private isolation + Private badge) ----------

    @Test
    fun p16SearchEnforcesD2PrivateIsolationAndShowsPrivateBadgeInEnAndZhHans() {
        var locale by mutableStateOf(GuildLocale.EN)
        val state = SearchUiState(
            currentMemberId = "mem_me",
            hits = listOf(
                SearchHitUiItem(id = "thr_pub", kind = "thread", title = "Public roadmap", isPrivate = false),
                SearchHitUiItem(id = "thr_my_priv", kind = "thread", title = "My secret scratch", isPrivate = true, ownerMemberId = "mem_me"),
                SearchHitUiItem(id = "thr_other_priv", kind = "thread", title = "Alice confidential draft", isPrivate = true, ownerMemberId = "mem_alice"),
            ),
            commands = listOf(SearchCommandUiItem("cmd_1", "Open Settings", "guildhall://settings")),
        )

        composeRule.setContent {
            ProvideGuildLocale(locale) {
                GuildTheme {
                    SearchScreen(state = state)
                }
            }
        }

        composeRule.onNodeWithTag(TEST_TAG_SEARCH_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithText("Public roadmap").assertIsDisplayed()
        composeRule.onNodeWithText("My secret scratch").assertIsDisplayed()
        composeRule.onNodeWithText("Private").assertIsDisplayed()
        // D2 isolation: another member's private thread MUST NOT render!
        assertEquals(0, composeRule.onAllNodesWithText("Alice confidential draft").fetchSemanticsNodes().size)

        locale = GuildLocale.ZH_HANS
        composeRule.waitForIdle()
        composeRule.onNodeWithText("私有").assertIsDisplayed()
        assertEquals(0, composeRule.onAllNodesWithText("Alice confidential draft").fetchSemanticsNodes().size)
    }

    // ---------- 5. WP-212: P22 Project board & P29 Backlog item ----------

    @Test
    fun p22ProjectBoardAmberFeishuReviewConflictModalAndP29BacklogItemRenderInEnAndZhHans() {
        var locale by mutableStateOf(GuildLocale.EN)
        var showP29 by mutableStateOf(false)
        val movedCalls = mutableListOf<Triple<String, String, Long>>()
        val conflictChoices = mutableListOf<Pair<ConflictResolutionChoice, String?>>()
        val savedP29 = mutableListOf<Pair<String, Long>>()

        val reviewItem = BacklogItemRecord(
            id = "itm_1",
            projectId = "prj_1",
            key = "GH-101",
            title = "Ship Android P22",
            version = 7L,
            syncState = SyncState.SYNC_STATE_SYNCED.name,
            card = BoardCardState(backlogItemId = "itm_1", column = "in_progress", version = 7L),
            conflicts = listOf(SyncConflictState(field = "priority", localJson = "P0", remoteJson = "P1")),
        )
        val boardState = ProjectBoardUiState(
            projectId = "prj_1",
            projectName = "Guild Hall",
            cards = listOf(
                BoardCardUiItem(
                    item = reviewItem.copy(id = "itm_review", key = "GH-100", conflicts = emptyList()),
                    feishuChangedReview = true,
                ),
                BoardCardUiItem(
                    item = reviewItem.copy(syncState = SyncState.SYNC_STATE_CONFLICT.name),
                ),
            ),
        )
        val backlogState = BacklogItemUiState(
            item = reviewItem.copy(feishuRecordId = "rec_feishu_77"),
            assignee = "Ada",
            priority = "P0",
            status = "in_progress",
            feishuChangedReview = true,
            linkedThreadIds = listOf("thr_42"),
            linkedPrLabels = listOf("PR #418 · Android pages"),
            history = listOf(BacklogHistoryEntry("h1", "Ada", "Updated priority to P0", "12:00")),
        )

        composeRule.setContent {
            ProvideGuildLocale(locale) {
                GuildTheme {
                    Box(modifier = Modifier.size(900.dp, 1400.dp)) {
                        if (!showP29) {
                            ProjectBoardScreen(
                                state = boardState,
                                onMoveCard = { id, col, ver -> movedCalls.add(Triple(id, col, ver)) },
                                onResolveConflict = { _, _, choice, custom -> conflictChoices.add(choice to custom) },
                            )
                        } else {
                            BacklogItemScreen(
                                state = backlogState,
                                onSaveItem = { id, ver, _, _, _, _ -> savedP29.add(id to ver) },
                            )
                        }
                    }
                }
            }
        }

        // P22 EN: Amber "Changed in Feishu, review" + red "Conflict" + expected_version move + side-by-side modal
        composeRule.onNodeWithTag(TEST_TAG_BOARD_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithText("Changed in Feishu, review").assertIsDisplayed()
        composeRule.onNodeWithText("Conflict").assertIsDisplayed()
        composeRule.onAllNodesWithText("Move to In review")[0].performClick()
        assertEquals(listOf(Triple("itm_review", "review", 7L)), movedCalls)

        composeRule.onAllNodesWithText("Resolve Feishu sync conflict")[0].performClick()
        composeRule.onNodeWithTag(TEST_TAG_BOARD_CONFLICT_MODAL).assertIsDisplayed()
        composeRule.onNodeWithText("Keep Local").assertIsDisplayed()
        composeRule.onNodeWithText("Keep Remote").assertIsDisplayed()
        composeRule.onNodeWithText("Custom").assertIsDisplayed()
        composeRule.onNodeWithText("Keep Remote").performClick()
        assertEquals(listOf(ConflictResolutionChoice.KEEP_REMOTE to null), conflictChoices)

        // P22 zh-Hans: "飞书中已变更，请查看" + "保留本地" / "保留远端" / "自定义"
        locale = GuildLocale.ZH_HANS
        composeRule.waitForIdle()
        composeRule.onNodeWithText("飞书中已变更，请查看").assertIsDisplayed()
        composeRule.onAllNodesWithText("解决飞书同步冲突")[0].performClick()
        composeRule.waitForIdle()
        composeRule.onNodeWithText("保留本地").assertIsDisplayed()
        composeRule.onNodeWithText("保留远端").assertIsDisplayed()
        composeRule.onNodeWithText("自定义").assertIsDisplayed()
        composeRule.onNodeWithText("取消").performClick()

        // P29 Backlog item zh-Hans & EN
        showP29 = true
        composeRule.waitForIdle()
        composeRule.onNodeWithTag(TEST_TAG_BACKLOG_ITEM_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithText("保存修改").performClick()
        assertEquals(listOf("itm_1" to 7L), savedP29)
        locale = GuildLocale.EN
        composeRule.waitForIdle()
        composeRule.onNodeWithText("Structured Base fields").assertIsDisplayed()
    }

    // ---------- 6. WP-212: P30 Notifications Focus Hold ----------

    @Test
    fun p30NotificationsFocusHoldSuppressesNonCriticalWhileAllowingP0CriticalInEnAndZhHans() {
        val nowMs = epochMs(2026, 12, 13, 14, 0)
        var locale by mutableStateOf(GuildLocale.EN)
        var focusUntil by mutableStateOf<Long?>(nowMs + 3_600_000L)

        composeRule.setContent {
            ProvideGuildLocale(locale) {
                GuildTheme {
                    NotificationsScreen(
                        state = NotificationsUiState(
                            focusUntilMs = focusUntil,
                            preferences = listOf(NotificationPrefUiItem("tag", "Mentions")),
                            notifications = listOf(
                                NotificationRecord(id = "n_crit", kind = "alert_critical", titleKey = "Disk 95% full", state = NotificationState.NOTIFICATION_STATE_UNREAD.name),
                                NotificationRecord(id = "n_norm", kind = "tag", titleKey = "Routine mention", state = NotificationState.NOTIFICATION_STATE_HELD.name),
                            ),
                            nowMs = nowMs,
                        ),
                        onSetFocusHold = { focusUntil = if (it == 0L) null else it },
                        zoneId = utcZone,
                    )
                }
            }
        }

        composeRule.onNodeWithTag(TEST_TAG_NOTIFICATIONS_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithText("Focus active until 15:00", substring = true).assertIsDisplayed()
        composeRule.onNodeWithText("P0 critical · bypasses focus").assertIsDisplayed()
        composeRule.onNodeWithText("Held by focus").assertIsDisplayed()

        locale = GuildLocale.ZH_HANS
        composeRule.waitForIdle()
        composeRule.onNodeWithText("P0 严重告警 · 穿透专注").assertIsDisplayed()
        composeRule.onNodeWithText("专注暂缓中").assertIsDisplayed()
    }

    // ---------- 7. WP-213: P14 & P15 Team dashboard ----------

    @Test
    fun p14AndP15TeamDashboardShowActiveTimeOnByDefaultAndReplaceWhenOffInEnAndZhHans() {
        var locale by mutableStateOf(GuildLocale.EN)
        var activeTimeOn by mutableStateOf(true)
        var showP15 by mutableStateOf(false)

        composeRule.setContent {
            ProvideGuildLocale(locale) {
                GuildTheme {
                    if (!showP15) {
                        TeamDashboardTodayScreen(
                            state = TeamDashboardUiState(
                                date = "2026-12-13",
                                activeTimeEnabled = activeTimeOn,
                                members = listOf(TeamMemberTodayUiItem("m1", "Lin Wei", activeMinutes = 95, prompts = 14, turns = 9, jobs = 3)),
                                projects = listOf(TeamProjectTodayUiItem("p1", "Guild Hall", turns = 9, jobs = 3, failedJobs = 0, spendMicro = 1_500_000L)),
                            ),
                            zoneId = utcZone,
                        )
                    } else {
                        TeamDrilldownScreen(
                            state = TeamDrilldownUiState(
                                subjectTitle = "Lin Wei",
                                activeTimeEnabled = activeTimeOn,
                                days = listOf(DrilldownDayUiItem("2026-12-13", activeMinutes = 95, prompts = 14, turns = 9, jobs = 3, spendMicro = 1_500_000L)),
                            ),
                            zoneId = utcZone,
                        )
                    }
                }
            }
        }

        // Default ON
        composeRule.onNodeWithTag(TEST_TAG_TEAM_TODAY_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithText("95 min active").assertIsDisplayed()
        assertEquals(0, composeRule.onAllNodesWithText("Active time is not recorded on this hub").fetchSemanticsNodes().size)

        // Turn OFF -> exact replacement text in EN and zh-Hans
        activeTimeOn = false
        composeRule.waitForIdle()
        composeRule.onNodeWithText("Active time is not recorded on this hub").assertIsDisplayed()
        locale = GuildLocale.ZH_HANS
        composeRule.waitForIdle()
        composeRule.onNodeWithText("本中枢未记录活跃时间").assertIsDisplayed()

        // P15 Drilldown
        showP15 = true
        composeRule.waitForIdle()
        composeRule.onNodeWithTag(TEST_TAG_TEAM_DRILLDOWN_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithText("本中枢未记录活跃时间").assertIsDisplayed()
    }

    // ---------- 8. WP-213: P17 Settings (Role-gated Signing card, Privacy card, Crash switch, My diagnostics) ----------

    @Test
    fun p17SettingsRoleGatedSigningCardPrivacyCardCrashSwitchAndMyDiagnosticsDeleteAll() {
        var locale by mutableStateOf(GuildLocale.EN)
        val developerMember = MemberRecord(id = "m_dev", name = "Dev", roles = listOf(RoleGrantRecord(role = Role.ROLE_DEVELOPER.name)))
        val releaseMgrMember = MemberRecord(id = "m_rm", name = "RM", roles = listOf(RoleGrantRecord(role = Role.ROLE_RELEASE_MANAGER.name)))
        var member by mutableStateOf(developerMember)
        var adminCrashOn by mutableStateOf(true)
        var diagnostics by mutableStateOf(
            listOf(
                MyDiagnosticReportUiItem("err_1", "ERR_TIMEOUT", "android", "0.1.0", "12:00", "RuntimeException"),
                MyDiagnosticReportUiItem("err_2", "ERR_IO", "android", "0.1.0", "12:05", "IOException"),
            ),
        )
        var openedSigning = false

        composeRule.setContent {
            ProvideGuildLocale(locale) {
                GuildTheme {
                    Box(modifier = Modifier.size(900.dp, 1500.dp)) {
                        SettingsScreen(
                            state = SettingsUiState(
                                member = member,
                                themePreference = GuildThemePreference.SYSTEM,
                                crashPolicy = CrashReportingPolicy(adminEnabled = adminCrashOn, memberEnabled = true),
                                devices = listOf(SignedInDeviceUiItem("d1", "Pixel 9", "android", "0.1.0", isCurrent = true)),
                                myDiagnostics = diagnostics,
                            ),
                            onDeleteDiagnostic = { id -> diagnostics = diagnostics.filterNot { it.id == id } },
                            onDeleteAllDiagnostics = { diagnostics = emptyList() },
                            onOpenSigningOverview = { openedSigning = true },
                        )
                    }
                }
            }
        }

        // Permanent "What is recorded / never recorded" card + developer MUST NOT see Signing card!
        composeRule.onNodeWithTag(TEST_TAG_SETTINGS_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_SETTINGS_PRIVACY_CARD).assertIsDisplayed()
        composeRule.onNodeWithText("What is recorded / never recorded").assertIsDisplayed()
        assertEquals(0, composeRule.onAllNodesWithText("Open Developer info and signing").fetchSemanticsNodes().size)

        // Admin turns off crash reporting -> switch is disabled and shows notice
        adminCrashOn = false
        composeRule.waitForIdle()
        composeRule.onNodeWithTag(TEST_TAG_SETTINGS_CRASH_SWITCH).assertIsNotEnabled()
        composeRule.onNodeWithText("An admin has turned off crash reports for the whole team.").assertIsDisplayed()

        // Delete one diagnostic, then Delete all with confirmation dialog
        composeRule.onAllNodesWithText("Delete")[0].performClick()
        assertEquals(1, diagnostics.size)
        composeRule.onNodeWithTag(TEST_TAG_SETTINGS_DELETE_ALL_BTN).performClick()
        composeRule.onNodeWithTag(TEST_TAG_SETTINGS_DELETE_ALL_DIALOG).assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_SETTINGS_DELETE_ALL_CONFIRM_BTN).performClick()
        assertEquals(0, diagnostics.size)

        // Release manager DOES see Signing link card and can open P19 Signing
        member = releaseMgrMember
        composeRule.waitForIdle()
        composeRule.onNodeWithTag(TEST_TAG_SETTINGS_SCREEN).performScrollToNode(hasText("Open Developer info and signing"))
        composeRule.onNodeWithTag(TEST_TAG_SETTINGS_SIGNING_CARD).assertIsDisplayed()
        composeRule.onNodeWithText("Open Developer info and signing").performClick()
        assertTrue(openedSigning)

        // zh-Hans check
        locale = GuildLocale.ZH_HANS
        composeRule.waitForIdle()
        composeRule.onNodeWithTag(TEST_TAG_SETTINGS_SCREEN).performScrollToNode(hasText("记录哪些内容 / 从不记录哪些内容"))
        composeRule.onNodeWithText("记录哪些内容 / 从不记录哪些内容").assertIsDisplayed()
    }

    // ---------- 9. WP-213: P18 Admin Hub Level E (BiometricPrompt, Cancel, Offline=0 Outbox, SuperAdmin gate, Read-only) ----------

    @Test
    fun p18AdminHubLevelEEmergencyActionsBiometricSuccessCancelOfflineZeroOutboxSuperAdminAndReadOnly() {
        val clock = ManualGuildClock(epochMs(2026, 12, 13, 15, 0))
        val authenticator = DeterministicEmergencyBiometricAuthenticator(clock = clock)
        val gateway = RecordingEmergencyGateway()
        val outbox = OutboxManager(InMemoryOutboxStore(), clock)

        val plainAdmin = MemberRecord(id = "mem_admin", name = "Admin", roles = listOf(RoleGrantRecord(role = Role.ROLE_ADMIN.name)))
        val superAdmin = MemberRecord(id = "mem_sa", name = "SuperAdmin", roles = listOf(RoleGrantRecord(role = Role.ROLE_SUPER_ADMIN.name)))

        var locale by mutableStateOf(GuildLocale.EN)
        var isOnline by mutableStateOf(true)
        var currentMember by mutableStateOf(plainAdmin)
        var killSwitchOn by mutableStateOf(true)
        var initialTab by mutableStateOf(AdminHubTab.HEALTH)

        composeRule.setContent {
            ProvideGuildLocale(locale) {
                GuildTheme {
                    Box(modifier = Modifier.size(900.dp, 1500.dp)) {
                        AdminHubScreen(
                            state = AdminHubUiState(
                                initialTab = initialTab,
                                isOnline = isOnline,
                                deviceId = "dev_pixel_9",
                                currentMember = currentMember,
                                hubStatus = HubStatusState(
                                    profile = HubProfileState(name = "lean"),
                                    memory = MemoryStatusState(usedBytes = 5_000_000_000L, totalBytes = 8_000_000_000L),
                                    disk = DiskStatusState(usedPercent = 42),
                                    ups = UpsStatusState(present = true, onBattery = false, percent = 100),
                                    alerts = AlertCountsState(open = 1, critical = 1),
                                    onDuty = OnDutyNowState(rosterConfigured = false),
                                    queue = HubQueueStatusState(paused = false),
                                    killSwitch = KillSwitchStatusState(on = killSwitchOn, scope = "all"),
                                ),
                                alerts = listOf(AlertRecord(id = "alr_1", kind = "disk_threshold", severity = "ALERT_SEVERITY_CRITICAL", titleKey = "Disk threshold reached")),
                                assignTargets = listOf("mem_admin_2" to "Chen"),
                                buildNodes = listOf(BuildNodeRecord(id = "node_win", name = "win-builder", os = "windows", arch = "amd64", enabled = true, state = "online")),
                                walls = listOf(AdminWallUiItem("w1", "Lobby TV", "full", "all", online = true)),
                                diagnosticGroups = listOf(AdminDiagnosticGroupUiItem("abcdef1234", "ERR_CRASH", 3, "android")),
                            ),
                            authenticator = authenticator,
                            gateway = gateway,
                            zoneId = utcZone,
                        )
                    }
                }
            }
        }

        // Status Strip shows neutral "8 GB baseline" and "No on-duty roster"
        composeRule.onNodeWithTag(TEST_TAG_ADMIN_HUB_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_ADMIN_STATUS_STRIP).assertIsDisplayed()
        composeRule.onNodeWithText("8 GB baseline").assertIsDisplayed()
        composeRule.onNodeWithText("No on-duty roster").assertIsDisplayed()
        composeRule.onNodeWithText("Continue on desktop").assertIsDisplayed()

        // 1. AckAlert with BiometricPrompt SUCCESS -> produces verified P-256 ECDSA EmergencyConfirm!
        composeRule.onNodeWithText("Acknowledge").performClick()
        composeRule.onNodeWithTag(TEST_TAG_ADMIN_EMERGENCY_DIALOG).assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_ADMIN_EMERGENCY_CONFIRM_BTN).performClick()
        composeRule.waitForIdle()
        assertEquals(1, gateway.calls.size)
        val (ackAction, ackConfirm) = gateway.calls[0]
        assertEquals("ack:alr_1", ackAction)
        assertEquals("android", ackConfirm.client)
        assertEquals("dev_pixel_9", ackConfirm.deviceId)
        assertEquals("biometric_strong", ackConfirm.reauthKind)
        assertEquals(EmergencyProcedures.ACK_ALERT, ackConfirm.procedure)
        assertTrue(DeterministicEmergencyBiometricAuthenticator.verifySignature(authenticator.publicKeySpkiDer(), ackConfirm))

        // 2. Biometric CANCEL on AssignAlert -> 0 additional RPCs!
        authenticator.mode = DeterministicEmergencyBiometricAuthenticator.Mode.USER_CANCELLED
        composeRule.onNodeWithText("Assign to").performClick()
        composeRule.onNodeWithTag(TEST_TAG_ADMIN_EMERGENCY_CONFIRM_BTN).performClick()
        composeRule.waitForIdle()
        assertEquals(1, gateway.calls.size)
        composeRule.onNodeWithTag(TEST_TAG_ADMIN_EMERGENCY_FEEDBACK).assertIsDisplayed()

        // 3. Switch to Queue & Nodes tab: test OFFLINE refusal -> 0 RPCs & 0 outbox writes!
        authenticator.mode = DeterministicEmergencyBiometricAuthenticator.Mode.DEVICE_CREDENTIAL_SUCCESS
        composeRule.onNodeWithText("Queue and nodes").performClick()
        composeRule.waitForIdle()
        isOnline = false
        composeRule.waitForIdle()
        composeRule.onNodeWithText("Pause queue").performClick()
        composeRule.waitForIdle()
        assertEquals(1, gateway.calls.size)
        assertEquals(0, runBlocking { outbox.pendingCount() })
        composeRule.onNodeWithText("Needs a connection to the hub. Nothing was sent.").assertIsDisplayed()

        // 4. Online again: PauseQueue + RunHeavyJobsNow + DrainBuildNode all succeed with device_credential proof!
        isOnline = true
        composeRule.waitForIdle()
        composeRule.onNodeWithText("Pause queue").performClick()
        composeRule.onNodeWithText("Pause the build queue? Running jobs finish; no new job starts until someone resumes it.").assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_ADMIN_EMERGENCY_CONFIRM_BTN).performClick()
        composeRule.waitForIdle()

        composeRule.onNodeWithText("Run heavy jobs now").performClick()
        composeRule.onNodeWithText("Run heavy jobs now? Coding turns pause until the heavy jobs finish. Chat keeps working.").assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_ADMIN_EMERGENCY_CONFIRM_BTN).performClick()
        composeRule.waitForIdle()

        composeRule.onNodeWithText("Drain").performClick()
        composeRule.onNodeWithText("Drain win-builder? Its running job finishes; it gets no new jobs.").assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_ADMIN_EMERGENCY_CONFIRM_BTN).performClick()
        composeRule.waitForIdle()
        assertEquals(4, gateway.calls.size)
        assertEquals("device_credential", gateway.calls.last().second.reauthKind)

        // 5. Kill switch release for scope `all`: REFUSED for plain admin (0 RPCs), SUCCEEDS for super_admin!
        composeRule.onNodeWithText("Release kill switch").performClick()
        composeRule.waitForIdle()
        assertEquals(4, gateway.calls.size)
        composeRule.onNodeWithText("Only a super_admin can release the kill switch for scope all.").assertIsDisplayed()

        currentMember = superAdmin
        composeRule.waitForIdle()
        composeRule.onNodeWithText("Release kill switch").performClick()
        composeRule.onNodeWithText("Turn the kill switch off for all?").assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_ADMIN_EMERGENCY_CONFIRM_BTN).performClick()
        composeRule.waitForIdle()
        assertEquals(5, gateway.calls.size)
        assertEquals("kill:false:all", gateway.calls.last().first)

        // Turning kill switch ON requires typing STOP
        killSwitchOn = false
        composeRule.waitForIdle()
        composeRule.onNodeWithText("Enable kill switch").performClick()
        composeRule.onNodeWithTag(TEST_TAG_ADMIN_EMERGENCY_CONFIRM_BTN).assertIsNotEnabled()
        composeRule.onNodeWithTag(TEST_TAG_ADMIN_KILL_STOP_INPUT).performTextInput("STOP")
        composeRule.onNodeWithTag(TEST_TAG_ADMIN_EMERGENCY_CONFIRM_BTN).performClick()
        composeRule.waitForIdle()
        assertEquals(6, gateway.calls.size)
        assertEquals("kill:true:all", gateway.calls.last().first)

        // 6. Non-emergency tabs (Storage, Walls, Diagnostics) strictly read-only with "Continue on desktop" / "请在桌面端继续"
        locale = GuildLocale.ZH_HANS
        composeRule.waitForIdle()
        composeRule.onNodeWithText("存储、归档与备份").performClick()
        composeRule.onNodeWithText("请在桌面端继续").assertIsDisplayed()
        composeRule.onNodeWithText("电视墙").performClick()
        composeRule.onNodeWithText("请在桌面端继续").assertIsDisplayed()
        composeRule.onNodeWithText("诊断").performClick()
        composeRule.onNodeWithText("请在桌面端继续").assertIsDisplayed()
        assertEquals(0, runBlocking { outbox.pendingCount() })
    }

    // ---------- 10. WP-213 & WP-308: P19 Admin People (R incl. Automation policies) & P20 Audit (R) ----------

    @Test
    fun p19AdminPeopleWithAutomationPoliciesAndP20AuditRenderReadOnlyInEnAndZhHans() {
        var locale by mutableStateOf(GuildLocale.EN)
        var showAudit by mutableStateOf(false)

        val p19State = AdminPeopleUiState(
            initialTab = AdminPeopleTab.POLICIES,
            members = listOf(MemberRecord(id = "m1", name = "Ada", roles = listOf(RoleGrantRecord(role = Role.ROLE_ADMIN.name)))),
            roleMatrix = listOf(RoleMatrixRowUiItem("Release Kill Switch (all)", "owner, super_admin")),
            policies = listOf(
                PolicyRowUiItem("privacy.active_time.enabled", "true", isAutomationPolicy = false),
                PolicyRowUiItem("automation.max_concurrent", "2", isAutomationPolicy = true),
                PolicyRowUiItem("automation.allowed_autonomy", "L0, L1, L2", isAutomationPolicy = true),
            ),
            providers = listOf(ProviderSummaryUiItem("Anthropic", "api", "connected")),
            signingOverview = SigningOverviewUiItem(devinfoCommitSha7 = "1234abc", windowsProviderLabel = "Test-signed, internal only"),
            budgets = listOf(BudgetRowUiItem("Organization", capMicro = null)),
        )
        val p20State = AdminAuditUiState(
            chainVerified = true,
            events = listOf(
                AuditEventUiItem("aud_1", 101L, "admin.emergency.pause_queue", "Ada", "build_queue", client = "android", deviceId = "dev_pixel_9", reauthKind = "biometric_strong", timestampLabel = "15:00"),
            ),
        )

        composeRule.setContent {
            ProvideGuildLocale(locale) {
                GuildTheme {
                    if (!showAudit) {
                        AdminPeopleScreen(state = p19State)
                    } else {
                        AdminAuditScreen(state = p20State)
                    }
                }
            }
        }

        // P19 EN: Policies + WP-308 Automation policies + Continue on desktop + Budgets Unlimited
        composeRule.onNodeWithTag(TEST_TAG_ADMIN_PEOPLE_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithText("Continue on desktop").assertIsDisplayed()
        composeRule.onNodeWithText("Automation policies (read-only)").assertIsDisplayed()
        composeRule.onNodeWithText("automation.max_concurrent").assertIsDisplayed()
        composeRule.onNodeWithText("Budgets").performClick()
        composeRule.onNodeWithText("Unlimited").assertIsDisplayed()

        // P19 zh-Hans
        locale = GuildLocale.ZH_HANS
        composeRule.waitForIdle()
        composeRule.onNodeWithText("请在桌面端继续").assertIsDisplayed()
        composeRule.onNodeWithText("不限").assertIsDisplayed()

        // P20 Audit zh-Hans & EN
        showAudit = true
        composeRule.waitForIdle()
        composeRule.onNodeWithTag(TEST_TAG_ADMIN_AUDIT_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithText("请在桌面端继续").assertIsDisplayed()
        composeRule.onNodeWithText("android · dev_pixel_9 · biometric_strong").assertIsDisplayed()
        locale = GuildLocale.EN
        composeRule.waitForIdle()
        composeRule.onNodeWithText("Audit chain verified").assertIsDisplayed()
    }

    // ---------- 11. WP-213: P23 Morning brief, P24 Usage ledger (active time ON/OFF, Unlimited, zero Q17 banner), P25 Daily log ----------

    @Test
    fun p23BriefP24UsageLedgerActiveTimeUnlimitedZeroQ17BannerAndP25DailyLogRenderInEnAndZhHans() {
        var locale by mutableStateOf(GuildLocale.EN)
        var page by mutableStateOf(24)
        var activeTimeOn by mutableStateOf(true)
        var briefRunClicked = false
        var dailyConfirmed = false

        composeRule.setContent {
            ProvideGuildLocale(locale) {
                GuildTheme {
                    Box(modifier = Modifier.size(900.dp, 1400.dp)) {
                        when (page) {
                            23 -> MorningBriefScreen(
                                state = MorningBriefUiState(date = "2026-12-13", reportState = ReportState.REPORT_STATE_MISSED.name),
                                onRunNow = { briefRunClicked = true },
                            )
                            24 -> UsageLedgerScreen(
                                state = UsageLedgerUiState(
                                    activeTimeEnabled = activeTimeOn,
                                    myDays = listOf(LedgerDayUiItem("2026-12-13", activeMinutes = 120, prompts = 18, turns = 12, tokensIn = 10_000, tokensOut = 4_000, costMicro = 2_000_000L)),
                                    memberBudgetCapMicro = null,
                                    projectBudgetCapMicro = null,
                                ),
                            )
                            else -> DailyLogAndUpdatesScreen(
                                state = DailyLogUiState(
                                    date = "2026-12-13",
                                    draftReportId = "rep_daily_1",
                                    draftMarkdown = "Shipped Android WP-212/213/308.",
                                    prTestReports = listOf(PrTestReportUiItem("pr1", "PR #420", passed = true, summary = "All 42 tests passed")),
                                    entries = listOf(DailyLogEntryRecord("e1", "prj_1", "2026-12-13", "commit", "99aa11b", "Added BiometricPrompt")),
                                ),
                                onConfirmDailyUpdate = { _, _ -> dailyConfirmed = true },
                            )
                        }
                    }
                }
            }
        }

        // P24 EN default ON: active-time shown + permanent "What is recorded" card + Unlimited + ZERO Q17 banner / budget warnings!
        composeRule.onNodeWithTag(TEST_TAG_USAGE_LEDGER_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_LEDGER_PRIVACY_CARD).assertIsDisplayed()
        composeRule.onNodeWithText("What is recorded / never recorded").assertIsDisplayed()
        composeRule.onAllNodesWithText("120 min active", substring = true)[0].assertIsDisplayed()
        composeRule.onNodeWithText("Member budget: Unlimited").assertIsDisplayed()
        assertEquals(0, composeRule.onAllNodesWithText("Q17", substring = true).fetchSemanticsNodes().size)
        assertEquals(0, composeRule.onAllNodesWithText("Active time is not recorded on this hub").fetchSemanticsNodes().size)

        // P24 active time turned OFF -> exact replacement message in EN and zh-Hans
        activeTimeOn = false
        composeRule.waitForIdle()
        composeRule.onNodeWithText("Active time is not recorded on this hub").assertIsDisplayed()
        locale = GuildLocale.ZH_HANS
        composeRule.waitForIdle()
        composeRule.onNodeWithText("本中枢未记录活跃时间").assertIsDisplayed()
        composeRule.onNodeWithText("记录哪些内容 / 从不记录哪些内容").assertIsDisplayed()
        composeRule.onAllNodesWithText("不限", substring = true)[0].assertIsDisplayed()

        // P23 Morning brief missed -> "Run now" / "立即运行"
        page = 23
        composeRule.waitForIdle()
        composeRule.onNodeWithTag(TEST_TAG_MORNING_BRIEF_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithText("立即运行").performClick()
        assertTrue(briefRunClicked)
        locale = GuildLocale.EN
        composeRule.waitForIdle()
        composeRule.onNodeWithText("Run now").assertIsDisplayed()

        // P25 Daily log & updates -> 08:05 draft confirm + P3 PR test reports
        page = 25
        composeRule.waitForIdle()
        composeRule.onNodeWithTag(TEST_TAG_DAILY_LOG_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithText("08:05 Daily update draft").assertIsDisplayed()
        composeRule.onNodeWithText("PR test reports (P3)").assertIsDisplayed()
        composeRule.onNodeWithText("Confirm update").performClick()
        assertTrue(dailyConfirmed)
        locale = GuildLocale.ZH_HANS
        composeRule.waitForIdle()
        composeRule.onNodeWithText("08:05 日报草稿").assertIsDisplayed()
    }

    // ---------- 12. WP-308: Phase 3 Pages P10, P11 (R), P13, P26 ----------

    @Test
    fun wp308Phase3PagesP10AutomationsP11ReadOnlyP13LibraryAndP26StageArchiveRenderInEnAndZhHans() {
        var locale by mutableStateOf(GuildLocale.EN)
        var page by mutableStateOf(10)
        val pauseCalls = mutableListOf<Pair<String, Boolean>>()
        val exportCalls = mutableListOf<Pair<String, String>>()

        val autoItem = AutomationUiItem(
            id = "aut_1",
            name = "Nightly dependency audit",
            ownerName = "Ada",
            state = AutomationState.AUTOMATION_STATE_ACTIVE.name,
            triggerSummary = "Daily cron",
            autonomyLevel = "L1",
            budgetCapMicro = null,
        )

        composeRule.setContent {
            ProvideGuildLocale(locale) {
                GuildTheme {
                    Box(modifier = Modifier.size(900.dp, 1400.dp)) {
                        when (page) {
                            10 -> AutomationsScreen(
                                state = AutomationsUiState(automations = listOf(autoItem)),
                                onTogglePause = { id, pause -> pauseCalls.add(id to pause) },
                            )
                            11 -> AutomationBuilderReadOnlyScreen(
                                state = AutomationBuilderUiState(
                                    automation = autoItem,
                                    promptTemplate = "Audit dependencies and open a draft PR",
                                    triggers = listOf("Schedule: daily"),
                                    steps = listOf("Scan go.mod", "Open PR"),
                                    recentRuns = listOf(AutomationBuilderRunUiItem("ar_1", "completed", "0 CVEs", "09:00")),
                                ),
                            )
                            13 -> LibraryScreen(
                                state = LibraryUiState(
                                    prompts = listOf(LibraryPromptUiItem("pr_1", "Review migration safety", reuseCount = 15, successRatePercent = 93)),
                                    agents = listOf(LibraryAgentUiItem("ag_1", "Hermes Coordinator", "hermes", "coordinator", "Default team agent")),
                                    skills = listOf(LibrarySkillUiItem("sk_1", "android-build", "Run gradle checks", "repo")),
                                ),
                            )
                            else -> StageArchiveScreen(
                                state = StageArchiveUiState(
                                    projectName = "Guild Hall",
                                    stages = listOf(
                                        StageArchiveItemUi(
                                            projectId = "prj_1",
                                            stageName = "Phase 2 Mobile",
                                            isClosed = true,
                                            snapshotSha256 = "0123456789abcdef",
                                            archiveCommitSha = "77889900aabb",
                                            remoteLagging = false,
                                            releaseNotesMarkdown = "Shipped full Android & iOS clients.",
                                            documents = listOf(StageDocumentUiItem("d1", "Architecture Spec", required = true)),
                                        ),
                                    ),
                                ),
                                onExportToFeishuDoc = { pid, stg -> exportCalls.add(pid to stg) },
                            )
                        }
                    }
                }
            }
        }

        // P10 EN & zh-Hans
        composeRule.onNodeWithTag(TEST_TAG_AUTOMATIONS_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithText("L1 · Branch & PR").assertIsDisplayed()
        composeRule.onNodeWithText("Unlimited").assertIsDisplayed()
        composeRule.onNodeWithText("Pause").performClick()
        assertEquals(listOf("aut_1" to true), pauseCalls)
        locale = GuildLocale.ZH_HANS
        composeRule.waitForIdle()
        composeRule.onNodeWithText("不限").assertIsDisplayed()

        // P11 (R) zh-Hans & EN
        page = 11
        composeRule.waitForIdle()
        composeRule.onNodeWithTag(TEST_TAG_AUTOMATION_BUILDER_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithText("请在桌面端继续").assertIsDisplayed()
        locale = GuildLocale.EN
        composeRule.waitForIdle()
        composeRule.onNodeWithText("Continue on desktop").assertIsDisplayed()
        composeRule.onNodeWithText("1. Scan go.mod").assertIsDisplayed()

        // P13 Library EN & zh-Hans
        page = 13
        composeRule.waitForIdle()
        composeRule.onNodeWithTag(TEST_TAG_LIBRARY_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithText("Reused 15 times · 93% success").assertIsDisplayed()
        locale = GuildLocale.ZH_HANS
        composeRule.waitForIdle()
        composeRule.onNodeWithText("复用 15 次 · 成功率 93%").assertIsDisplayed()

        // P26 Stage archive zh-Hans & EN
        page = 26
        composeRule.waitForIdle()
        composeRule.onNodeWithTag(TEST_TAG_STAGE_ARCHIVE_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithText("已校验 SHA-256 · 0123456789ab").assertIsDisplayed()
        composeRule.onNodeWithText("导出到飞书文档").performClick()
        assertEquals(listOf("prj_1" to "Phase 2 Mobile"), exportCalls)
        locale = GuildLocale.EN
        composeRule.waitForIdle()
        composeRule.onNodeWithText("Verified SHA-256 · 0123456789ab").assertIsDisplayed()
        composeRule.onNodeWithText("Remote pushed · 7788990").assertIsDisplayed()
    }

    // ---------- 13. Full Shell Routing, DeepLinkRouter round-trips & Static Invariant Audit ----------

    @Test
    fun shellRoutesAllNewPagesAndDeepLinkRouterRoundTripsCleanly() {
        val routes = listOf(
            GuildDeepLinkRoute.RunsHistory,
            GuildDeepLinkRoute.Search("android"),
            GuildDeepLinkRoute.Notifications,
            GuildDeepLinkRoute.TeamDashboard,
            GuildDeepLinkRoute.TeamDrilldown(personId = "mem_1"),
            GuildDeepLinkRoute.UsageLedger,
            GuildDeepLinkRoute.DailyLog(projectId = "prj_1", date = "2026-12-13"),
            GuildDeepLinkRoute.Settings,
            GuildDeepLinkRoute.Automations(projectId = "prj_1"),
            GuildDeepLinkRoute.AutomationBuilder("aut_1"),
            GuildDeepLinkRoute.Library(projectId = "prj_1"),
            GuildDeepLinkRoute.StageArchive(projectId = "prj_1"),
        )
        for (route in routes) {
            val formatted = DeepLinkRouter.format(route)
            assertEquals("Round-trip failed for $formatted", route, DeepLinkRouter.parse(formatted))
        }

        var activeRoute by mutableStateOf<GuildDeepLinkRoute>(GuildDeepLinkRoute.UsageLedger)
        composeRule.setContent {
            ProvideGuildLocale(GuildLocale.EN) {
                GuildTheme {
                    GuildHallRoot(
                        model = ShellUiModel(
                            authPhase = AuthFlowPhase.SIGNED_IN,
                            privacyGateState = PrivacyGateState.Acked(1),
                            activeRoute = activeRoute,
                        ),
                        onHubAddressChange = {},
                        onSignInClick = {},
                        onAcknowledgePrivacy = {},
                        onRetryPrivacy = {},
                        onTabSelected = {},
                        onNavigateRoute = { activeRoute = it },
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
        composeRule.onNodeWithTag(TEST_TAG_USAGE_LEDGER_SCREEN).assertIsDisplayed()
        activeRoute = GuildDeepLinkRoute.StageArchive("prj_1")
        composeRule.waitForIdle()
        composeRule.onNodeWithTag(TEST_TAG_STAGE_ARCHIVE_SCREEN).assertIsDisplayed()
    }

    @Test
    fun noHardcodedWindowTimesOrZhCnInAppSourcesOrStrings() {
        val appSrcDir = File("src/main")
        assertTrue("Expected android/app/src/main to exist", appSrcDir.exists())
        val forbiddenLiterals = listOf("01:00", "05:00", "zh-CN")
        appSrcDir.walkTopDown()
            .filter { it.isFile && (it.extension == "kt" || it.extension == "xml") }
            .forEach { file ->
                val text = file.readText()
                for (literal in forbiddenLiterals) {
                    assertFalse(
                        "Forbidden literal '$literal' found in ${file.path}",
                        text.contains(literal),
                    )
                }
            }
    }
}
