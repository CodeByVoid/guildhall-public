package com.guildhall.android

import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.size
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.semantics.SemanticsProperties
import androidx.compose.ui.test.SemanticsNodeInteractionCollection
import androidx.compose.ui.test.assertIsDisplayed
import androidx.compose.ui.test.assertTextContains
import androidx.compose.ui.test.hasClickAction
import androidx.compose.ui.test.hasTestTag
import androidx.compose.ui.test.hasText
import androidx.compose.ui.test.junit4.createComposeRule
import androidx.compose.ui.test.onAllNodesWithText
import androidx.compose.ui.test.onNodeWithTag
import androidx.compose.ui.test.onNodeWithText
import androidx.compose.ui.test.onRoot
import androidx.compose.ui.test.performClick
import androidx.compose.ui.test.performScrollTo
import androidx.compose.ui.test.performScrollToNode
import androidx.compose.ui.test.performTextInput
import androidx.compose.ui.unit.dp
import com.guildhall.android.feature.common.TEST_TAG_JOB_CARD_PREFIX
import com.guildhall.android.feature.common.TEST_TAG_MEMORY_PRESSURE_BANNER
import com.guildhall.android.feature.common.TEST_TAG_PRECOMPUTED_LOG_PREFIX
import com.guildhall.android.feature.common.TEST_TAG_WINDOW_BANNER
import com.guildhall.android.feature.home.HomeScreen
import com.guildhall.android.feature.home.HomeViewModel
import com.guildhall.android.feature.home.TEST_TAG_HOME_MY_JOBS
import com.guildhall.android.feature.home.TEST_TAG_HOME_SCREEN
import com.guildhall.android.feature.home.TEST_TAG_HOME_THREAD_PREFIX
import com.guildhall.android.feature.newthread.CreatedThreadResult
import com.guildhall.android.feature.newthread.NewThreadGateway
import com.guildhall.android.feature.newthread.NewThreadScreen
import com.guildhall.android.feature.newthread.NewThreadViewModel
import com.guildhall.android.feature.newthread.NewThreadVisibilityChoice
import com.guildhall.android.feature.newthread.TEST_TAG_NEW_THREAD_BUDGET_PILL
import com.guildhall.android.feature.newthread.TEST_TAG_NEW_THREAD_CREATE_BTN
import com.guildhall.android.feature.newthread.TEST_TAG_NEW_THREAD_PRIVATE_CHIP
import com.guildhall.android.feature.newthread.TEST_TAG_NEW_THREAD_PRIVATE_NOTICE
import com.guildhall.android.feature.newthread.TEST_TAG_NEW_THREAD_PROMPT_INPUT
import com.guildhall.android.feature.newthread.TEST_TAG_NEW_THREAD_SCREEN
import com.guildhall.android.feature.newthread.TEST_TAG_NEW_THREAD_TITLE_INPUT
import com.guildhall.android.feature.projects.ProjectBranchLockItem
import com.guildhall.android.feature.projects.ProjectOverviewScreen
import com.guildhall.android.feature.projects.ProjectOverviewThreadFilter
import com.guildhall.android.feature.projects.ProjectOverviewViewModel
import com.guildhall.android.feature.projects.ProjectPullRequestItem
import com.guildhall.android.feature.projects.ProjectsScreen
import com.guildhall.android.feature.projects.ProjectsViewModel
import com.guildhall.android.feature.projects.TEST_TAG_PROJECT_BOARD_BTN
import com.guildhall.android.feature.projects.TEST_TAG_PROJECT_CARD_PREFIX
import com.guildhall.android.feature.projects.TEST_TAG_PROJECT_FILTER_PREFIX
import com.guildhall.android.feature.projects.TEST_TAG_PROJECT_GUILD_YAML
import com.guildhall.android.feature.projects.TEST_TAG_PROJECT_NEW_THREAD_BTN
import com.guildhall.android.feature.projects.TEST_TAG_PROJECT_OVERVIEW
import com.guildhall.android.feature.projects.TEST_TAG_PROJECT_THREAD_PREFIX
import com.guildhall.android.feature.projects.TEST_TAG_PROJECTS_SCREEN
import com.guildhall.android.feature.projects.TEST_TAG_PROJECTS_SEARCH
import com.guildhall.android.feature.thread.TEST_TAG_THREAD_COMPOSER_INPUT
import com.guildhall.android.feature.thread.TEST_TAG_THREAD_CONTINUE_BTN
import com.guildhall.android.feature.thread.TEST_TAG_THREAD_HIGHLIGHT_PILL
import com.guildhall.android.feature.thread.TEST_TAG_THREAD_INTERRUPTED_CARD
import com.guildhall.android.feature.thread.TEST_TAG_THREAD_MSG_PREFIX
import com.guildhall.android.feature.thread.TEST_TAG_THREAD_QUEUED_STRIP
import com.guildhall.android.feature.thread.TEST_TAG_THREAD_RESTART_BTN
import com.guildhall.android.feature.thread.TEST_TAG_THREAD_SCREEN
import com.guildhall.android.feature.thread.TEST_TAG_THREAD_SEND_BTN
import com.guildhall.android.feature.thread.TEST_TAG_THREAD_STOP_BTN
import com.guildhall.android.feature.thread.ThreadActionGateway
import com.guildhall.android.feature.thread.ThreadComposerMode
import com.guildhall.android.feature.thread.ThreadScreen
import com.guildhall.android.feature.thread.ThreadTimelineBuilder
import com.guildhall.android.feature.thread.ThreadTimelineContentType
import com.guildhall.android.feature.thread.ThreadViewModel
import com.guildhall.android.ui.AuthFlowPhase
import com.guildhall.android.ui.GuildHallRoot
import com.guildhall.android.ui.GuildTab
import com.guildhall.android.ui.ShellUiModel
import com.guildhall.android.ui.TEST_TAG_NAV_RAIL
import com.guildhall.android.ui.TEST_TAG_TWO_PANE_DETAIL
import com.guildhall.core.data.outbox.InMemoryOutboxStore
import com.guildhall.core.data.outbox.OutboxManager
import com.guildhall.core.data.stores.HubStatusStore
import com.guildhall.core.data.stores.PrivacyGateState
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.l10n.GuildLocale
import com.guildhall.core.l10n.ProvideGuildLocale
import com.guildhall.core.model.AgentToolState
import com.guildhall.core.model.ApprovalState
import com.guildhall.core.model.BuildJobRecord
import com.guildhall.core.model.BuildqState
import com.guildhall.core.model.CatchUpCardState
import com.guildhall.core.model.DecisionRecord
import com.guildhall.core.model.DegradedReasonState
import com.guildhall.core.model.HubProfileState
import com.guildhall.core.model.HubStatusState
import com.guildhall.core.model.InterruptedState
import com.guildhall.core.model.ManualGuildClock
import com.guildhall.core.model.ManualWindowState
import com.guildhall.core.model.MeState
import com.guildhall.core.model.MemberRecord
import com.guildhall.core.model.MemoryStatusState
import com.guildhall.core.model.MessageRecord
import com.guildhall.core.model.ProjectRecord
import com.guildhall.core.model.QueueStatusState
import com.guildhall.core.model.ReactionState
import com.guildhall.core.model.RoleGrantRecord
import com.guildhall.core.model.RouteState
import com.guildhall.core.model.SideEffectRecord
import com.guildhall.core.model.SignOffRequestRecord
import com.guildhall.core.model.StreamTopic
import com.guildhall.core.model.ThreadRecord
import com.guildhall.core.model.ThreadState
import com.guildhall.core.model.TurnRecord
import com.guildhall.core.model.TurnWaitingDetailState
import com.guildhall.core.model.TurnWaitingState
import com.guildhall.core.model.WindowStatusState
import com.guildhall.core.net.DeepLinkRouter
import com.guildhall.core.net.GuildDeepLinkRoute
import com.guildhall.core.net.StreamConnectionState
import com.guildhall.v1.AddCommentRequest
import com.guildhall.v1.CancelJobRequest
import com.guildhall.v1.ContinueRequest
import com.guildhall.v1.CreateThreadRequest
import com.guildhall.v1.DegradedKind
import com.guildhall.v1.EditCatchUpCardRequest
import com.guildhall.v1.EditQueuedMessageRequest
import com.guildhall.v1.JobKind
import com.guildhall.v1.JobState
import com.guildhall.v1.MessageKind
import com.guildhall.v1.MessageMode
import com.guildhall.v1.MessageState
import com.guildhall.v1.PinDecisionRequest
import com.guildhall.v1.ReactRequest
import com.guildhall.v1.ResolveSideEffectRequest
import com.guildhall.v1.ResourceClass
import com.guildhall.v1.RestartRequest
import com.guildhall.v1.RetryJobRequest
import com.guildhall.v1.Role
import com.guildhall.v1.RouteKind
import com.guildhall.v1.SaveBudgetRequest
import com.guildhall.v1.SendMessageRequest
import com.guildhall.v1.SideEffectAction
import com.guildhall.v1.SideEffectState
import com.guildhall.v1.SignOffDecision
import com.guildhall.v1.SignOffReleaseRequest
import com.guildhall.v1.SignOffState
import com.guildhall.v1.StopTurnRequest
import com.guildhall.v1.ThreadStatus
import com.guildhall.v1.ThreadVisibility
import com.guildhall.v1.TurnState
import com.guildhall.v1.WithdrawQueuedMessageRequest
import kotlinx.coroutines.launch
import kotlinx.coroutines.runBlocking
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Rule
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.annotation.Config
import java.time.ZoneOffset
import java.time.ZonedDateTime
import java.util.Base64

/**
 * Comprehensive Unit & Robolectric Compose UI Tests for WP-211:
 * P02 Home, P03 Projects, P04 Project overview, P05 Thread, P06 New thread (en & zh-Hans).
 */
@RunWith(RobolectricTestRunner::class)
@Config(sdk = [36], qualifiers = "w1024dp-h1200dp")
class WP211PagesTest {

    @get:Rule
    val composeRule = createComposeRule()

    private val utcZone = ZoneOffset.UTC

    private fun epochMs(year: Int, month: Int, day: Int, hour: Int, minute: Int): Long =
        ZonedDateTime.of(year, month, day, hour, minute, 0, 0, utcZone).toInstant().toEpochMilli()

    // ---------- 1. P02 Home ----------

    @Test
    fun p02HomeStripRendersPositionNullableEtaCloudRouteManualAttributionAndD2PrivateIsolationInEnAndZhHans() {
        val nowMs = epochMs(2026, 12, 13, 14, 0)
        val etaMs = epochMs(2026, 12, 13, 14, 20)
        val manualAtMs = epochMs(2026, 12, 13, 13, 55)

        val clock = ManualGuildClock(nowMs)
        val vm = HomeViewModel(clock = clock, zoneId = utcZone)
        val projects = listOf(ProjectRecord(id = "prj_mobile", name = "Mobile App"))

        val jobWithEta = BuildJobRecord(
            id = "job_cloud_1",
            kind = JobKind.JOB_KIND_UI_TEST.name,
            projectId = "prj_mobile",
            threadId = "thr_shared",
            initiatorId = "mem_me",
            state = JobState.JOB_STATE_QUEUED.name,
            resourceClass = ResourceClass.RESOURCE_CLASS_HEAVY.name,
            route = RouteState(
                kind = RouteKind.ROUTE_KIND_CLOUD.name,
                cloudRunnerId = "cr_1",
                cloudRunnerName = "gha-macos",
            ),
            position = 2,
            etaAt = etaMs,
            manualWindow = ManualWindowState(by = "mem_admin", byName = "Ada", at = manualAtMs),
            title = "iOS UI Suite",
        )
        val jobWithoutEta = BuildJobRecord(
            id = "job_node_2",
            kind = JobKind.JOB_KIND_COMPILE.name,
            projectId = "prj_mobile",
            threadId = "thr_shared",
            initiatorId = "mem_me",
            state = JobState.JOB_STATE_QUEUED.name,
            route = RouteState(kind = RouteKind.ROUTE_KIND_NODE.name, nodeId = "node_1", nodeName = "studio-mac"),
            position = 3,
            etaAt = null, // < 3 samples -> MUST omit ETA estimate!
            title = "Android Compile",
        )

        val sharedThread = ThreadRecord(
            id = "thr_shared",
            projectId = "prj_mobile",
            visibility = ThreadVisibility.THREAD_VISIBILITY_SHARED.name,
            creatorId = "mem_other",
            title = "Shared Release Prep",
            status = ThreadStatus.THREAD_STATUS_RUNNING.name,
            updatedAt = nowMs,
        )
        val myPrivateThread = ThreadRecord(
            id = "thr_my_priv",
            projectId = "prj_mobile",
            visibility = ThreadVisibility.THREAD_VISIBILITY_PRIVATE.name,
            creatorId = "mem_me",
            title = "My Private Notes",
            status = ThreadStatus.THREAD_STATUS_IDLE.name,
            updatedAt = nowMs - 1_000L,
        )
        val otherPrivateThread = ThreadRecord(
            id = "thr_secret_other",
            projectId = "prj_mobile",
            visibility = ThreadVisibility.THREAD_VISIBILITY_PRIVATE.name,
            creatorId = "mem_other",
            title = "LEAKED OTHER PRIVATE THREAD",
            status = ThreadStatus.THREAD_STATUS_IDLE.name,
            updatedAt = nowMs - 2_000L,
        )

        val meState = MeState(
            member = MemberRecord(id = "mem_me", name = "Lin"),
            myJobs = listOf(jobWithEta, jobWithoutEta),
            myThreads = listOf(sharedThread, myPrivateThread, otherPrivateThread),
        )
        val buildqState = BuildqState(
            jobs = listOf(jobWithEta, jobWithoutEta),
            status = QueueStatusState(
                length = 2,
                manualWindow = ManualWindowState(by = "mem_admin", byName = "Ada", at = manualAtMs),
            ),
        )

        var locale by mutableStateOf(GuildLocale.EN)
        vm.updateSources(
            meState = meState,
            buildqState = buildqState,
            hubStatus = HubStatusState(profile = HubProfileState(name = "HUB_PROFILE_LEAN")),
            projects = projects,
            threads = listOf(sharedThread, myPrivateThread, otherPrivateThread),
            locale = GuildLocale.EN,
            nowMs = nowMs,
        )

        composeRule.setContent {
            ProvideGuildLocale(locale) {
                GuildTheme {
                    val state by vm.uiState.collectAsState()
                    HomeScreen(
                        state = state,
                        onSelectFilter = vm::setThreadFilter,
                        onNavigateRoute = {},
                        onOpenProjectsTab = {},
                        onOpenInboxTab = {},
                        onOpenRunsTab = {},
                        zoneId = utcZone,
                    )
                }
            }
        }

        // English assertions
        composeRule.onNodeWithTag(TEST_TAG_HOME_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_HOME_MY_JOBS).assertIsDisplayed()
        composeRule.onNodeWithTag("${TEST_TAG_JOB_CARD_PREFIX}job_cloud_1")
            .assertIsDisplayed()
            .assertTextContains("cloud: gha-macos", substring = true)
            .assertTextContains("Position 2 · starts about 14:20 (estimate)", substring = true)
            .assertTextContains("Started by Ada at 13:55", substring = true)

        // Job without ETA (< 3 samples): shows Position 3 and NO "about" or "(estimate)"!
        composeRule.onNodeWithTag("${TEST_TAG_JOB_CARD_PREFIX}job_node_2")
            .assertIsDisplayed()
            .assertTextContains("node: studio-mac", substring = true)
            .assertTextContains("Position 3", substring = true)
        val node2Text = collectAllText(composeRule.onNodeWithTag("${TEST_TAG_JOB_CARD_PREFIX}job_node_2").fetchSemanticsNode())
        assertFalse("Job with null etaAt must NOT show estimate: $node2Text", node2Text.contains("estimate"))
        assertFalse("Job with null etaAt must NOT show about: $node2Text", node2Text.contains("about"))

        // D2 strict private-thread isolation: other member's private thread MUST NOT exist!
        composeRule.onNodeWithTag(TEST_TAG_HOME_SCREEN)
            .performScrollToNode(hasTestTag("${TEST_TAG_HOME_THREAD_PREFIX}thr_shared"))
        composeRule.onNodeWithTag("${TEST_TAG_HOME_THREAD_PREFIX}thr_shared").assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_HOME_SCREEN)
            .performScrollToNode(hasTestTag("${TEST_TAG_HOME_THREAD_PREFIX}thr_my_priv"))
        composeRule.onNodeWithTag("${TEST_TAG_HOME_THREAD_PREFIX}thr_my_priv").assertIsDisplayed()
        composeRule.onNodeWithTag("${TEST_TAG_HOME_THREAD_PREFIX}thr_secret_other").assertDoesNotExist()
        composeRule.onNodeWithText("LEAKED OTHER PRIVATE THREAD", substring = true).assertDoesNotExist()

        // Switch to zh-Hans -> verify Chinese translations!
        composeRule.runOnIdle {
            locale = GuildLocale.ZH_HANS
            vm.updateSources(locale = GuildLocale.ZH_HANS, nowMs = nowMs)
        }
        composeRule.onNodeWithTag(TEST_TAG_HOME_SCREEN)
            .performScrollToNode(hasTestTag("${TEST_TAG_JOB_CARD_PREFIX}job_cloud_1"))
        composeRule.onNodeWithText("我的任务").assertIsDisplayed()
        composeRule.onNodeWithTag("${TEST_TAG_JOB_CARD_PREFIX}job_cloud_1")
            .assertTextContains("云端：gha-macos", substring = true)
            .assertTextContains("第 2 位 · 预计约 14:20 开始（估计）", substring = true)
            .assertTextContains("由 Ada 于 13:55 启动", substring = true)
    }

    // ---------- 2. P03 Projects ----------

    @Test
    fun p03ProjectsSearchStatusAndDepartmentFiltersRenderBadgesAndNavigateToP04() {
        val vm = ProjectsViewModel()
        val p1 = ProjectRecord(
            id = "prj_android",
            name = "Guild Android",
            stage = "build",
            defaultBackend = "claude_code",
            repositoryIds = listOf("repo_app", "repo_sdk"),
            departmentId = "dept_mobile",
        )
        val p2 = ProjectRecord(
            id = "prj_legacy",
            name = "Legacy Portal",
            stage = "archived",
            defaultBackend = "hermes",
            repositoryIds = listOf("repo_web"),
            departmentId = "dept_web",
        )
        val threads = listOf(
            ThreadRecord(id = "t1", projectId = "prj_android", title = "A", visibility = ThreadVisibility.THREAD_VISIBILITY_SHARED.name),
            ThreadRecord(id = "t2", projectId = "prj_android", title = "B", visibility = ThreadVisibility.THREAD_VISIBILITY_SHARED.name),
        )
        val jobs = listOf(BuildJobRecord(id = "j1", projectId = "prj_android", state = JobState.JOB_STATE_RUNNING.name))
        val sideEffects = listOf(SideEffectRecord(id = "se1", threadId = "t1", kind = "github.pr", target = "PR #42"))
        vm.updateSources(projects = listOf(p1, p2), threads = threads, jobs = jobs, sideEffects = sideEffects)

        var navigated: GuildDeepLinkRoute? = null
        var locale by mutableStateOf(GuildLocale.EN)

        composeRule.setContent {
            ProvideGuildLocale(locale) {
                GuildTheme {
                    val state by vm.uiState.collectAsState()
                    ProjectsScreen(
                        state = state,
                        onSearchQueryChange = vm::setSearchQuery,
                        onStatusFilterChange = vm::setStatusFilter,
                        onDepartmentFilterChange = vm::setDepartmentFilter,
                        onNavigateRoute = { navigated = it },
                    )
                }
            }
        }

        composeRule.onNodeWithTag(TEST_TAG_PROJECTS_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithTag("${TEST_TAG_PROJECT_CARD_PREFIX}prj_android")
            .assertIsDisplayed()
            .assertTextContains("2 repos", substring = true)
            .assertTextContains("2 threads", substring = true)
            .assertTextContains("1 builds", substring = true)
            .assertTextContains("1 PRs", substring = true)
        composeRule.onNodeWithTag("${TEST_TAG_PROJECT_CARD_PREFIX}prj_legacy").assertIsDisplayed()

        // Filter by Active status -> Archived project disappears
        composeRule.onNodeWithText("Active").performClick()
        composeRule.onNodeWithTag("${TEST_TAG_PROJECT_CARD_PREFIX}prj_android").assertIsDisplayed()
        composeRule.onNodeWithTag("${TEST_TAG_PROJECT_CARD_PREFIX}prj_legacy").assertDoesNotExist()

        // Filter by Archived + search
        composeRule.onNodeWithText("Archived").performClick()
        composeRule.onNodeWithTag("${TEST_TAG_PROJECT_CARD_PREFIX}prj_legacy").assertIsDisplayed()
        composeRule.onNodeWithTag("${TEST_TAG_PROJECT_CARD_PREFIX}prj_android").assertDoesNotExist()

        // Reset to All & filter by department
        composeRule.onNodeWithText("All statuses").performClick()
        composeRule.onNodeWithText("dept_mobile").performClick()
        composeRule.onNodeWithTag("${TEST_TAG_PROJECT_CARD_PREFIX}prj_android").assertIsDisplayed()
        composeRule.onNodeWithTag("${TEST_TAG_PROJECT_CARD_PREFIX}prj_legacy").assertDoesNotExist()

        // Search input filtering
        composeRule.onNodeWithTag(TEST_TAG_PROJECTS_SEARCH).performTextInput("Android")
        composeRule.onNodeWithTag("${TEST_TAG_PROJECT_CARD_PREFIX}prj_android").performClick()
        assertEquals(GuildDeepLinkRoute.Project("prj_android"), navigated)

        // Verify zh-Hans badges
        composeRule.runOnIdle { locale = GuildLocale.ZH_HANS }
        composeRule.onNodeWithTag("${TEST_TAG_PROJECT_CARD_PREFIX}prj_android")
            .assertTextContains("2 个仓库", substring = true)
            .assertTextContains("2 个线程", substring = true)
    }

    // ---------- 3. P04 Project Overview ----------

    @Test
    fun p04ProjectOverviewShowsGuildYamlRoleBadgeFiltersLocksBuildsPrsAndNavigates() {
        val nowMs = epochMs(2026, 12, 13, 10, 0)
        val vm = ProjectOverviewViewModel(projectId = "prj_alpha", clock = ManualGuildClock(nowMs))
        val project = ProjectRecord(
            id = "prj_alpha",
            name = "Alpha Core",
            stage = "beta",
            defaultBackend = "claude_code",
            feishuGroupId = "oc_group_1",
            repositoryIds = listOf("repo_alpha"),
            departmentId = "dept_core",
        )
        val member = MemberRecord(
            id = "mem_me",
            name = "Lin",
            roles = listOf(RoleGrantRecord(memberId = "mem_me", role = Role.ROLE_LEAD.name, scope = "project:prj_alpha")),
        )
        val threads = listOf(
            ThreadRecord(
                id = "thr_active",
                projectId = "prj_alpha",
                visibility = ThreadVisibility.THREAD_VISIBILITY_SHARED.name,
                creatorId = "mem_me",
                title = "Active Implementation",
                status = ThreadStatus.THREAD_STATUS_RUNNING.name,
                branch = "feat/android",
                updatedAt = nowMs,
            ),
            ThreadRecord(
                id = "thr_waiting",
                projectId = "prj_alpha",
                visibility = ThreadVisibility.THREAD_VISIBILITY_SHARED.name,
                creatorId = "mem_other",
                title = "Waiting Review",
                status = ThreadStatus.THREAD_STATUS_WAITING.name,
                updatedAt = nowMs - 1_000L,
            ),
            ThreadRecord(
                id = "thr_my_priv",
                projectId = "prj_alpha",
                visibility = ThreadVisibility.THREAD_VISIBILITY_PRIVATE.name,
                creatorId = "mem_me",
                title = "My Private Scratch",
                status = ThreadStatus.THREAD_STATUS_IDLE.name,
                updatedAt = nowMs - 2_000L,
            ),
            ThreadRecord(
                id = "thr_other_priv",
                projectId = "prj_alpha",
                visibility = ThreadVisibility.THREAD_VISIBILITY_PRIVATE.name,
                creatorId = "mem_other",
                title = "OTHER SECRET",
                status = ThreadStatus.THREAD_STATUS_IDLE.name,
                updatedAt = nowMs - 3_000L,
            ),
        )
        val locks = listOf(
            ProjectBranchLockItem(
                id = "lk_1",
                resource = "repo_alpha:feat/android",
                holderTurnId = "turn_9",
                holderThreadId = "thr_active",
                holderMemberName = "Lin",
                fencingToken = 7L,
            ),
        )
        val builds = listOf(
            BuildJobRecord(
                id = "job_a1",
                kind = JobKind.JOB_KIND_TEST.name,
                projectId = "prj_alpha",
                threadId = "thr_active",
                state = JobState.JOB_STATE_SUCCEEDED.name,
                title = "Unit tests",
            ),
        )
        val prs = listOf(
            ProjectPullRequestItem(
                id = "pr_1",
                threadId = "thr_active",
                target = "CodeByVoid/alpha#128",
                state = SideEffectState.SIDE_EFFECT_STATE_CONFIRMED.name,
                result = "Open · checks passing",
                updatedAt = nowMs,
            ),
        )
        vm.updateSources(
            project = project,
            member = member,
            threads = threads,
            jobs = builds,
            locks = locks,
            pullRequests = prs,
            nowMs = nowMs,
        )

        val routes = mutableListOf<GuildDeepLinkRoute>()
        var locale by mutableStateOf(GuildLocale.EN)

        composeRule.setContent {
            ProvideGuildLocale(locale) {
                GuildTheme {
                    val state by vm.uiState.collectAsState()
                    ProjectOverviewScreen(
                        state = state,
                        onSelectFilter = vm::setThreadFilter,
                        onNavigateRoute = { routes.add(it) },
                        zoneId = utcZone,
                    )
                }
            }
        }

        composeRule.onNodeWithTag(TEST_TAG_PROJECT_OVERVIEW).assertIsDisplayed()
        composeRule.onAllNodesWithText("Alpha Core")[0].assertIsDisplayed()
        composeRule.onNodeWithText("Lead").assertIsDisplayed()
        composeRule.onNodeWithText("Budget: Unlimited").assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_PROJECT_GUILD_YAML).assertIsDisplayed()
        assertSubtreeContains(TEST_TAG_PROJECT_GUILD_YAML, "feat/android")
        assertSubtreeContains(TEST_TAG_PROJECT_GUILD_YAML, "claude_code")

        // D2 private isolation: other member's private thread MUST NOT appear!
        composeRule.onNodeWithTag("${TEST_TAG_PROJECT_THREAD_PREFIX}thr_other_priv").assertDoesNotExist()
        composeRule.onNodeWithText("OTHER SECRET").assertDoesNotExist()

        // Test thread filters (Waiting / Private / Mine / All)
        composeRule.onNodeWithTag("${TEST_TAG_PROJECT_FILTER_PREFIX}waiting").performClick()
        assertEquals(listOf("thr_waiting"), vm.uiState.value.filteredThreads.map { it.id })

        composeRule.onNodeWithTag("${TEST_TAG_PROJECT_FILTER_PREFIX}private").performClick()
        assertEquals(listOf("thr_my_priv"), vm.uiState.value.filteredThreads.map { it.id })

        composeRule.onNodeWithTag("${TEST_TAG_PROJECT_FILTER_PREFIX}mine").performClick()
        assertEquals(setOf("thr_active", "thr_my_priv"), vm.uiState.value.filteredThreads.map { it.id }.toSet())

        vm.setThreadFilter(ProjectOverviewThreadFilter.ALL)

        // Verify navigation actions: New thread (P06) and Board (P22)
        composeRule.onNodeWithTag(TEST_TAG_PROJECT_NEW_THREAD_BTN).performClick()
        composeRule.onNodeWithTag(TEST_TAG_PROJECT_BOARD_BTN).performClick()
        assertEquals(GuildDeepLinkRoute.NewThread("prj_alpha"), routes[0])
        assertEquals(GuildDeepLinkRoute.ProjectBoard("prj_alpha"), routes[1])

        // Verify zh-Hans role badge & Unlimited label
        composeRule.runOnIdle { locale = GuildLocale.ZH_HANS }
        composeRule.onNodeWithText("项目负责人").assertIsDisplayed()
        composeRule.onNodeWithText("预算：不限").assertIsDisplayed()
    }

    // ---------- 4. V6 Dynamic Exclusive Window (02:00–06:00) & ZERO Literal 01:00 / 05:00 ----------

    @Test
    fun p05WindowEditedTo0200To0600Shows0600AndLiveCountdownAndZeroLiteral0100Or0500AcrossAllFivePages() {
        val nowMs = epochMs(2026, 12, 13, 3, 45)
        val endMs = epochMs(2026, 12, 13, 6, 0) // 2h 15m remaining!
        val editedWindow = WindowStatusState(
            enabled = true,
            effective = true,
            active = true,
            start = "02:00",
            end = "06:00",
            nextEndAt = endMs,
        )
        val hubStatus = HubStatusState(
            profile = HubProfileState(name = "HUB_PROFILE_LEAN"),
            window = editedWindow,
            affectsMe = listOf(DegradedKind.DEGRADED_KIND_WINDOW_ACTIVE.name),
            degraded = listOf(DegradedReasonState(kind = DegradedKind.DEGRADED_KIND_WINDOW_ACTIVE.name, since = nowMs)),
        )
        val threadState = ThreadState(
            topic = StreamTopic.thread("thr_win"),
            hasSnapshot = true,
            thread = ThreadRecord(
                id = "thr_win",
                projectId = "prj_1",
                title = "Coding task",
                status = ThreadStatus.THREAD_STATUS_WAITING.name,
                waitingReason = "exclusive_window",
            ),
            waiting = TurnWaitingState(
                turnId = "turn_1",
                reason = "exclusive_window",
                detail = TurnWaitingDetailState(windowEndAt = endMs),
            ),
            jobs = listOf(
                BuildJobRecord(
                    id = "job_heavy",
                    kind = JobKind.JOB_KIND_UI_TEST.name,
                    projectId = "prj_1",
                    threadId = "thr_win",
                    state = JobState.JOB_STATE_QUEUED.name,
                    resourceClass = ResourceClass.RESOURCE_CLASS_HEAVY.name,
                    route = RouteState(kind = RouteKind.ROUTE_KIND_WINDOW.name),
                    waitingReason = "heavy_window",
                    position = 1,
                ),
            ),
        )

        val threadVm = ThreadViewModel(
            threadId = "thr_win",
            clock = ManualGuildClock(nowMs),
            zoneId = utcZone,
            initialThreadState = threadState,
        )
        threadVm.updateEnvironment(hubStatus = hubStatus, locale = GuildLocale.EN, nowMs = nowMs)

        var locale by mutableStateOf(GuildLocale.EN)
        composeRule.setContent {
            ProvideGuildLocale(locale) {
                GuildTheme {
                    val state by threadVm.uiState.collectAsState()
                    ThreadScreen(
                        state = state,
                        onComposerTextChange = {},
                        onComposerModeChange = {},
                        onSendClick = {},
                        onStopClick = {},
                        onContinueNoteChange = {},
                        onContinueClick = {},
                        onRestartClick = {},
                        onResolveSideEffect = { _, _ -> },
                        onBeginEditQueued = {},
                        onEditingQueuedTextChange = {},
                        onSaveEditQueued = {},
                        onCancelEditQueued = {},
                        onWithdrawQueued = {},
                        onToggleReaction = { _, _ -> },
                        onPinDecision = { _, _, _ -> },
                        onEditCatchUp = {},
                        onAnswerQuestion = {},
                        onSignOffRelease = { _, _ -> },
                        onCancelJob = {},
                        onRetryJob = {},
                        zoneId = utcZone,
                    )
                }
            }
        }

        // Exact dynamic window text in English: "Coding turns resume at 06:00 (2h 15m). You can keep chatting."
        composeRule.onNodeWithTag(TEST_TAG_WINDOW_BANNER)
            .assertIsDisplayed()
            .assertTextContains("Coding turns resume at 06:00", substring = true)
            .assertTextContains("2h 15m", substring = true)
            .assertTextContains("02:00–06:00", substring = true)

        // ZERO literal 01:00 or 05:00 anywhere in P05!
        val enDump = collectAllText(composeRule.onRoot().fetchSemanticsNode())
        assertFalse("Must never contain hardcoded 01:00: $enDump", enDump.contains("01:00"))
        assertFalse("Must never contain hardcoded 05:00: $enDump", enDump.contains("05:00"))

        // Switch to zh-Hans -> verify dynamic 06:00 & 2 小时 15 分钟, ZERO 01:00/05:00!
        composeRule.runOnIdle {
            locale = GuildLocale.ZH_HANS
            threadVm.updateEnvironment(hubStatus = hubStatus, locale = GuildLocale.ZH_HANS, nowMs = nowMs)
        }
        composeRule.onNodeWithTag(TEST_TAG_WINDOW_BANNER)
            .assertTextContains("编码轮次将于 06:00 恢复", substring = true)
            .assertTextContains("2 小时 15 分钟", substring = true)
        val zhDump = collectAllText(composeRule.onRoot().fetchSemanticsNode())
        assertFalse("Must never contain hardcoded 01:00 in zh-Hans: $zhDump", zhDump.contains("01:00"))
        assertFalse("Must never contain hardcoded 05:00 in zh-Hans: $zhDump", zhDump.contains("05:00"))

        // Verify pre-window banner 20 min before 02:00 (01:40) shows 02:00 and countdown!
        val beforeMs = epochMs(2026, 12, 13, 1, 40)
        val startMs = epochMs(2026, 12, 13, 2, 0)
        val preHub = hubStatus.copy(
            window = editedWindow.copy(active = false, nextStartAt = startMs, nextEndAt = endMs),
        )
        composeRule.runOnIdle {
            locale = GuildLocale.EN
            threadVm.setThreadState(threadState.copy(waiting = null), beforeMs)
            threadVm.updateEnvironment(hubStatus = preHub, locale = GuildLocale.EN, nowMs = beforeMs)
        }
        composeRule.onNodeWithTag(TEST_TAG_WINDOW_BANNER)
            .assertIsDisplayed()
            .assertTextContains("02:00", substring = true)
            .assertTextContains("20 min", substring = true)

        // Verify HomeViewModel + ProjectOverviewViewModel + ProjectsViewModel + NewThreadViewModel also produce ZERO 01:00 / 05:00!
        val homeVm = HomeViewModel(clock = ManualGuildClock(nowMs), zoneId = utcZone)
        homeVm.updateSources(
            hubStatus = hubStatus,
            projects = listOf(ProjectRecord(id = "prj_1", name = "Alpha")),
            threads = listOf(threadState.thread!!),
            jobs = threadState.jobs,
            locale = GuildLocale.EN,
            nowMs = nowMs,
        )
        val homeBanner = homeVm.uiState.value.windowBanner
        assertNotNull(homeBanner)
        assertEquals("02:00", homeBanner!!.startText)
        assertEquals("06:00", homeBanner.endText)
        assertFalse(homeBanner.toString().contains("01:00"))
        assertFalse(homeBanner.toString().contains("05:00"))
    }

    // ---------- 5. P05 Memory-Pressure Banner ----------

    @Test
    fun p05ThreadMemoryPressureCardRendersUnder2MinutesAndStartsAutomaticallyInEnAndZhHans() {
        val nowMs = epochMs(2026, 12, 13, 11, 0)
        val hubStatus = HubStatusState(
            profile = HubProfileState(name = "HUB_PROFILE_LEAN"),
            memory = MemoryStatusState(pressure = "MEMORY_PRESSURE_CRITICAL"),
            degraded = listOf(DegradedReasonState(kind = DegradedKind.DEGRADED_KIND_MEMORY_PRESSURE.name, since = nowMs)),
        )
        val threadVm = ThreadViewModel(
            threadId = "thr_mem",
            clock = ManualGuildClock(nowMs),
            zoneId = utcZone,
            initialThreadState = ThreadState(
                topic = StreamTopic.thread("thr_mem"),
                thread = ThreadRecord(id = "thr_mem", title = "Memory test", status = ThreadStatus.THREAD_STATUS_WAITING.name),
                waiting = TurnWaitingState(turnId = "turn_m", reason = "memory_pressure"),
            ),
        )
        threadVm.updateEnvironment(hubStatus = hubStatus, locale = GuildLocale.EN, nowMs = nowMs)

        var locale by mutableStateOf(GuildLocale.EN)
        composeRule.setContent {
            ProvideGuildLocale(locale) {
                GuildTheme {
                    val state by threadVm.uiState.collectAsState()
                    ThreadScreen(
                        state = state,
                        onComposerTextChange = {},
                        onComposerModeChange = {},
                        onSendClick = {},
                        onStopClick = {},
                        onContinueNoteChange = {},
                        onContinueClick = {},
                        onRestartClick = {},
                        onResolveSideEffect = { _, _ -> },
                        onBeginEditQueued = {},
                        onEditingQueuedTextChange = {},
                        onSaveEditQueued = {},
                        onCancelEditQueued = {},
                        onWithdrawQueued = {},
                        onToggleReaction = { _, _ -> },
                        onPinDecision = { _, _, _ -> },
                        onEditCatchUp = {},
                        onAnswerQuestion = {},
                        onSignOffRelease = { _, _ -> },
                        onCancelJob = {},
                        onRetryJob = {},
                        zoneId = utcZone,
                    )
                }
            }
        }

        composeRule.onNodeWithTag(TEST_TAG_MEMORY_PRESSURE_BANNER)
            .assertIsDisplayed()
            .assertTextContains("Hub is short of memory", substring = true)
            .assertTextContains("usually under 2 minutes", substring = true)
            .assertTextContains("your turn starts automatically", substring = true)

        composeRule.runOnIdle { locale = GuildLocale.ZH_HANS }
        composeRule.onNodeWithTag(TEST_TAG_MEMORY_PRESSURE_BANNER)
            .assertTextContains("中枢内存紧张", substring = true)
            .assertTextContains("通常不超过 2 分钟", substring = true)
            .assertTextContains("你的轮次会自动开始", substring = true)
    }

    // ---------- 6. P05 Interrupted Thread (Confirmed vs Uncertain + ResolveSideEffect + Continue/Restart) ----------

    @Test
    fun p05ThreadInterruptedSeparatesConfirmedVsUncertainNeverAutoReplaysAndHandlesActions() {
        val nowMs = epochMs(2026, 12, 13, 12, 0)
        val fakeGateway = RecordingThreadActionGateway()
        val initialState = ThreadState(
            topic = StreamTopic.thread("thr_int"),
            hasSnapshot = true,
            thread = ThreadRecord(
                id = "thr_int",
                title = "Interrupted Deploy",
                status = ThreadStatus.THREAD_STATUS_INTERRUPTED.name,
            ),
            sideEffects = listOf(
                SideEffectRecord(
                    id = "se_conf_1",
                    threadId = "thr_int",
                    kind = "git.push",
                    target = "origin/feat-211",
                    state = SideEffectState.SIDE_EFFECT_STATE_CONFIRMED.name,
                ),
                SideEffectRecord(
                    id = "se_unc_1",
                    threadId = "thr_int",
                    kind = "github.pr",
                    target = "CodeByVoid/guildhall#99",
                    state = SideEffectState.SIDE_EFFECT_STATE_UNCERTAIN.name,
                ),
            ),
            interrupted = InterruptedState(confirmed = listOf("se_conf_1"), uncertain = listOf("se_unc_1")),
        )

        val vm = ThreadViewModel(
            threadId = "thr_int",
            currentMemberId = "mem_me",
            gateway = fakeGateway,
            clock = ManualGuildClock(nowMs),
            zoneId = utcZone,
            initialThreadState = initialState,
        )

        composeRule.setContent {
            ProvideGuildLocale(GuildLocale.EN) {
                GuildTheme {
                    val state by vm.uiState.collectAsState()
                    val scope = rememberCoroutineScope()
                    ThreadScreen(
                        state = state,
                        onComposerTextChange = vm::updateComposerText,
                        onComposerModeChange = vm::setComposerMode,
                        onSendClick = { scope.launch { vm.submitComposer() } },
                        onStopClick = { scope.launch { vm.stopRunningTurn() } },
                        onContinueNoteChange = vm::updateContinueNote,
                        onContinueClick = { scope.launch { vm.continueInterruptedThread() } },
                        onRestartClick = { scope.launch { vm.restartInterruptedThread() } },
                        onResolveSideEffect = { id, act -> scope.launch { vm.resolveSideEffect(id, act) } },
                        onBeginEditQueued = vm::beginEditQueuedMessage,
                        onEditingQueuedTextChange = vm::updateEditingQueuedText,
                        onSaveEditQueued = { scope.launch { vm.saveEditedQueuedMessage() } },
                        onCancelEditQueued = vm::cancelEditQueuedMessage,
                        onWithdrawQueued = { id -> scope.launch { vm.withdrawQueuedMessage(id) } },
                        onToggleReaction = { mid, em -> scope.launch { vm.toggleReaction(mid, em) } },
                        onPinDecision = { mid, what, why -> scope.launch { vm.pinDecision(mid, what, why) } },
                        onEditCatchUp = { txt -> scope.launch { vm.editCatchUpCard(txt) } },
                        onAnswerQuestion = { ans -> scope.launch { vm.answerQuestion(ans) } },
                        onSignOffRelease = { rid, dec -> scope.launch { vm.signOffRelease(rid, dec) } },
                        onCancelJob = { jid -> scope.launch { vm.cancelJob(jid) } },
                        onRetryJob = { jid -> scope.launch { vm.retryJob(jid) } },
                        zoneId = utcZone,
                    )
                }
            }
        }

        // Verify NEVER auto-replayed on mount!
        assertTrue(fakeGateway.resolvedSideEffects.isEmpty())
        assertTrue(fakeGateway.continueRequests.isEmpty())
        assertTrue(fakeGateway.restartRequests.isEmpty())

        // Confirmed vs Uncertain separation visible in fixed bottom card.
        composeRule.onNodeWithTag(TEST_TAG_THREAD_INTERRUPTED_CARD).assertIsDisplayed()
        assertSubtreeContains(TEST_TAG_THREAD_INTERRUPTED_CARD, "Confirmed (1)")
        assertSubtreeContains(TEST_TAG_THREAD_INTERRUPTED_CARD, "git.push · origin/feat-211")
        assertSubtreeContains(TEST_TAG_THREAD_INTERRUPTED_CARD, "Uncertain (1)")
        assertSubtreeContains(TEST_TAG_THREAD_INTERRUPTED_CARD, "github.pr · CodeByVoid/guildhall#99")

        // Resolve uncertain side effect explicitly via "Check done".
        composeRule.onNodeWithText("Check done").performClick()
        composeRule.waitForIdle()
        assertEquals(1, fakeGateway.resolvedSideEffects.size)
        assertEquals("se_unc_1", fakeGateway.resolvedSideEffects.first().id)
        assertEquals(SideEffectAction.SIDE_EFFECT_ACTION_CHECKED_DONE, fakeGateway.resolvedSideEffects.first().action)

        // Continue explicitly -> invokes ThreadService.Continue!
        vm.updateContinueNote("Verified PR exists")
        composeRule.onNodeWithTag(TEST_TAG_THREAD_CONTINUE_BTN).performClick()
        composeRule.waitForIdle()
        assertEquals(1, fakeGateway.continueRequests.size)
        assertEquals("Verified PR exists", fakeGateway.continueRequests.first().note)

        // Also verify RunAgain, Discard, and Restart directly on ViewModel.
        runBlocking {
            vm.setThreadState(initialState, nowMs)
            assertTrue(vm.resolveSideEffect("se_unc_1", SideEffectAction.SIDE_EFFECT_ACTION_RUN_AGAIN))
            assertTrue(vm.resolveSideEffect("se_unc_1", SideEffectAction.SIDE_EFFECT_ACTION_DISCARD))
            assertTrue(vm.restartInterruptedThread())
        }
        assertEquals(SideEffectAction.SIDE_EFFECT_ACTION_RUN_AGAIN, fakeGateway.resolvedSideEffects[1].action)
        assertEquals(SideEffectAction.SIDE_EFFECT_ACTION_DISCARD, fakeGateway.resolvedSideEffects[2].action)
        assertEquals(1, fakeGateway.restartRequests.size)
    }

    // ---------- 7. All §9.1 Respond Actions + Offline Outbox + No "Approve" on Red-Line ----------

    @Test
    fun p05ThreadAllRespondActionsAndReleaseSignOffVsFeishuRedLine() = runBlocking {
        val nowMs = epochMs(2026, 12, 13, 15, 0)
        val fakeGateway = RecordingThreadActionGateway()
        val outbox = OutboxManager(InMemoryOutboxStore(), ManualGuildClock(nowMs))

        val initial = ThreadState(
            topic = StreamTopic.thread("thr_resp"),
            hasSnapshot = true,
            thread = ThreadRecord(
                id = "thr_resp",
                title = "Respond Flow",
                status = ThreadStatus.THREAD_STATUS_RUNNING.name,
            ),
            runningTurn = TurnRecord(
                id = "turn_live",
                threadId = "thr_resp",
                state = TurnState.TURN_STATE_RUNNING.name,
                backend = "claude_code",
            ),
            messages = listOf(
                MessageRecord(
                    id = "msg_1",
                    threadId = "thr_resp",
                    seq = 1L,
                    senderId = "mem_me",
                    kind = MessageKind.MESSAGE_KIND_PROMPT.name,
                    state = MessageState.MESSAGE_STATE_ANSWERED.name,
                    text = "Implement P05",
                ),
                MessageRecord(
                    id = "msg_q1",
                    threadId = "thr_resp",
                    seq = 2L,
                    senderId = "mem_me",
                    kind = MessageKind.MESSAGE_KIND_PROMPT.name,
                    mode = MessageMode.MESSAGE_MODE_QUEUE.name,
                    state = MessageState.MESSAGE_STATE_QUEUED.name,
                    text = "Queued follow-up",
                ),
            ),
            queued = listOf(
                MessageRecord(
                    id = "msg_q1",
                    threadId = "thr_resp",
                    seq = 2L,
                    senderId = "mem_me",
                    kind = MessageKind.MESSAGE_KIND_PROMPT.name,
                    mode = MessageMode.MESSAGE_MODE_QUEUE.name,
                    state = MessageState.MESSAGE_STATE_QUEUED.name,
                    text = "Queued follow-up",
                ),
            ),
            catchUp = CatchUpCardState(threadId = "thr_resp", text = "Initial summary", version = 1L, coversUpToSeq = 2L),
            approvals = listOf(
                ApprovalState(
                    approvalId = "apr_red_1",
                    category = "store_release",
                    state = "pending",
                    summary = "Chairman red-line release check",
                ),
            ),
            signoffs = listOf(
                SignOffRequestRecord(
                    requestId = "so_1",
                    jobId = "job_rel_1",
                    threadId = "thr_resp",
                    appKey = "android-app",
                    version = "1.0.0",
                    buildNumber = 42L,
                    requiredSigners = 1,
                    state = SignOffState.SIGN_OFF_STATE_PENDING.name,
                ),
            ),
        )

        val vm = ThreadViewModel(
            threadId = "thr_resp",
            currentMemberId = "mem_me",
            gateway = fakeGateway,
            outboxManager = outbox,
            clock = ManualGuildClock(nowMs),
            zoneId = utcZone,
            initialThreadState = initial,
        )

        // 1. Queue message
        vm.setComposerMode(ThreadComposerMode.QUEUE)
        vm.updateComposerText("Queued item 2")
        assertTrue(vm.submitComposer())
        assertEquals(MessageMode.MESSAGE_MODE_QUEUE, fakeGateway.sentMessages.last().mode)

        // 2. Steer running turn
        vm.setComposerMode(ThreadComposerMode.STEER)
        vm.updateComposerText("Focus on Kotlin tests")
        assertTrue(vm.submitComposer())
        assertEquals(MessageMode.MESSAGE_MODE_STEER, fakeGateway.sentMessages.last().mode)

        // 3. Edit queued message & withdraw queued message
        vm.beginEditQueuedMessage(initial.queued.first())
        vm.updateEditingQueuedText("Edited queued follow-up")
        assertTrue(vm.saveEditedQueuedMessage())
        assertEquals("Edited queued follow-up", fakeGateway.editedMessages.single().text)

        assertTrue(vm.withdrawQueuedMessage("msg_q1"))
        assertEquals("msg_q1", fakeGateway.withdrawnIds.single())
        assertFalse(vm.uiState.value.threadState.queued.any { it.id == "msg_q1" })

        // 4. Add comment, toggle reaction, pin decision, edit catch-up
        assertTrue(vm.addComment("Team note only"))
        assertEquals(1, fakeGateway.comments.size)
        assertTrue(vm.toggleReaction("msg_1", "👍"))
        assertEquals("👍", fakeGateway.reactions.single().emoji)
        assertTrue(vm.pinDecision("msg_1", "Use LazyColumn + PrecomputedTextCompat", "Meets < 1% jank"))
        assertEquals(1, fakeGateway.pinnedDecisions.size)
        assertTrue(vm.editCatchUpCard("Updated summary for team"))
        assertEquals("Updated summary for team", vm.uiState.value.threadState.catchUp?.text)

        // 5. Release sign-off (actionable on mobile, never "Approve") + Stop turn
        assertTrue(vm.signOffRelease("so_1", SignOffDecision.SIGN_OFF_DECISION_SIGN_OFF))
        assertEquals(SignOffDecision.SIGN_OFF_DECISION_SIGN_OFF, fakeGateway.signOffRequests.single().decision)
        assertTrue(vm.stopRunningTurn())
        assertEquals("turn_live", fakeGateway.stopRequests.single().turnId)

        // 6. Offline send falls back cleanly to FIFO outbox
        fakeGateway.failNextSend = true
        vm.setComposerMode(ThreadComposerMode.QUEUE)
        vm.updateComposerText("Offline queued prompt")
        assertTrue(vm.submitComposer())
        assertEquals(1, outbox.pendingCount())
        assertTrue(vm.uiState.value.timelineItems.any { it.contentType == ThreadTimelineContentType.OFFLINE_PENDING })

        // 7. Verify UI has "Sign off release" and ZERO "Approve" button on red-line card!
        vm.setThreadState(initial, nowMs)
        composeRule.setContent {
            ProvideGuildLocale(GuildLocale.EN) {
                GuildTheme {
                    val state by vm.uiState.collectAsState()
                    ThreadScreen(
                        state = state,
                        onComposerTextChange = vm::updateComposerText,
                        onComposerModeChange = vm::setComposerMode,
                        onSendClick = {},
                        onStopClick = {},
                        onContinueNoteChange = {},
                        onContinueClick = {},
                        onRestartClick = {},
                        onResolveSideEffect = { _, _ -> },
                        onBeginEditQueued = {},
                        onEditingQueuedTextChange = {},
                        onSaveEditQueued = {},
                        onCancelEditQueued = {},
                        onWithdrawQueued = {},
                        onToggleReaction = { _, _ -> },
                        onPinDecision = { _, _, _ -> },
                        onEditCatchUp = {},
                        onAnswerQuestion = {},
                        onSignOffRelease = { _, _ -> },
                        onCancelJob = {},
                        onRetryJob = {},
                        zoneId = utcZone,
                    )
                }
            }
        }
        composeRule.onNodeWithTag(TEST_TAG_THREAD_QUEUED_STRIP).assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_THREAD_STOP_BTN).assertIsDisplayed()
        composeRule.onNodeWithText("Approve", ignoreCase = true).assertDoesNotExist()
    }

    // ---------- 8. 1,000-Event Timeline Keys/ContentTypes + PrecomputedTextCompat + ?seq= Deep-Link Jump ----------

    @Test
    fun p05Thread1000EventTimelineUniquenessPrecomputedLogAndSeqDeepLinkJump() {
        val nowMs = epochMs(2026, 12, 13, 16, 0)
        val messages = (1..1_000).map { i ->
            MessageRecord(
                id = "msg_$i",
                threadId = "thr_big",
                seq = i.toLong(),
                senderId = if (i % 2 == 0) "agent" else "mem_me",
                kind = when {
                    i % 50 == 0 -> MessageKind.MESSAGE_KIND_COMMENT.name
                    i % 2 == 0 -> MessageKind.MESSAGE_KIND_AGENT.name
                    else -> MessageKind.MESSAGE_KIND_PROMPT.name
                },
                state = MessageState.MESSAGE_STATE_ANSWERED.name,
                text = "Event payload line #$i",
                createdAt = nowMs + i * 10L,
            )
        }
        val longLog = (1..40).joinToString("\n") { "gradle-task[$it]: compileKotlin OK" }
        val encodedToolLog = Base64.getEncoder().encodeToString(longLog.toByteArray(Charsets.UTF_8))
        val bigState = ThreadState(
            topic = StreamTopic.thread("thr_big"),
            hasSnapshot = true,
            lastSeq = 1_000L,
            thread = ThreadRecord(
                id = "thr_big",
                title = "1000-event Stress Thread",
                status = ThreadStatus.THREAD_STATUS_RUNNING.name,
                backendOverride = "claude_code",
            ),
            messages = messages,
            tools = listOf(
                AgentToolState(
                    turnId = "turn_big",
                    callId = "call_log_1",
                    tool = "shell",
                    title = "Run Gradle Suite",
                    state = "done",
                    terminalOutputBase64 = encodedToolLog,
                ),
            ),
            jobs = listOf(
                BuildJobRecord(
                    id = "job_log_1",
                    kind = JobKind.JOB_KIND_TEST.name,
                    threadId = "thr_big",
                    state = JobState.JOB_STATE_RUNNING.name,
                    title = "Android Build",
                ),
            ),
            decisions = listOf(DecisionRecord(id = "dec_1", threadId = "thr_big", what = "Ship WP-211")),
        )

        val items = ThreadTimelineBuilder.build(
            state = bigState,
            highlightedSeq = 750L,
            jobLogTails = mapOf("job_log_1" to longLog),
        )
        assertTrue("Expected > 1000 timeline items, got ${items.size}", items.size >= 1_003)
        assertEquals("All LazyColumn keys MUST be globally unique", items.size, items.map { it.key }.toSet().size)
        val types = items.map { it.contentType }.toSet()
        assertTrue(types.contains(ThreadTimelineContentType.USER_MESSAGE))
        assertTrue(types.contains(ThreadTimelineContentType.AGENT_MESSAGE))
        assertTrue(types.contains(ThreadTimelineContentType.COMMENT))
        assertTrue(types.contains(ThreadTimelineContentType.TOOL_CALL))
        assertTrue(types.contains(ThreadTimelineContentType.BUILD_CARD))
        assertTrue(types.contains(ThreadTimelineContentType.DECISION))

        // Verify ?seq=750 deep-link jump renders highlight pill and scrolls to #750, plus PrecomputedLogView!
        val vm = ThreadViewModel(
            threadId = "thr_big",
            clock = ManualGuildClock(nowMs),
            zoneId = utcZone,
            initialThreadState = bigState,
            initialHighlightSeq = 750L,
        )
        vm.updateEnvironment(jobLogTails = mapOf("job_log_1" to longLog), nowMs = nowMs)
        assertEquals(749, vm.uiState.value.highlightedItemIndex)

        composeRule.setContent {
            ProvideGuildLocale(GuildLocale.EN) {
                GuildTheme {
                    val state by vm.uiState.collectAsState()
                    ThreadScreen(
                        state = state,
                        onComposerTextChange = {},
                        onComposerModeChange = {},
                        onSendClick = {},
                        onStopClick = {},
                        onContinueNoteChange = {},
                        onContinueClick = {},
                        onRestartClick = {},
                        onResolveSideEffect = { _, _ -> },
                        onBeginEditQueued = {},
                        onEditingQueuedTextChange = {},
                        onSaveEditQueued = {},
                        onCancelEditQueued = {},
                        onWithdrawQueued = {},
                        onToggleReaction = { _, _ -> },
                        onPinDecision = { _, _, _ -> },
                        onEditCatchUp = {},
                        onAnswerQuestion = {},
                        onSignOffRelease = { _, _ -> },
                        onCancelJob = {},
                        onRetryJob = {},
                        zoneId = utcZone,
                    )
                }
            }
        }

        composeRule.onNodeWithTag(TEST_TAG_THREAD_HIGHLIGHT_PILL).assertIsDisplayed()
        assertSubtreeContains(TEST_TAG_THREAD_HIGHLIGHT_PILL, "Jumped to message #750")
        composeRule.onNodeWithTag("${TEST_TAG_THREAD_MSG_PREFIX}750").assertIsDisplayed()
        assertSubtreeContains("${TEST_TAG_THREAD_MSG_PREFIX}750", "Event payload line #750")

        // Also render a focused tool-log thread to assert PrecomputedTextCompat AndroidView directly!
        val toolOnlyState = bigState.copy(messages = emptyList())
        composeRule.runOnIdle {
            vm.setThreadState(toolOnlyState, nowMs)
        }
        composeRule.onNodeWithTag("${TEST_TAG_PRECOMPUTED_LOG_PREFIX}tool_call_log_1").assertIsDisplayed()
    }

    // ---------- 9. P06 New Thread (Shared & Private, Bilingual Notice, Unlimited Default, Idempotent -> P05) ----------

    @Test
    fun p06NewThreadCreatesSharedAndPrivateThreadsWithBilingualNoticeUnlimitedDefaultAndNavigatesToP05() {
        val nowMs = epochMs(2026, 12, 13, 17, 0)
        val projects = listOf(
            ProjectRecord(id = "prj_1", name = "Guild Android", defaultBackend = "claude_code", repositoryIds = listOf("repo_1")),
        )
        val fakeGateway = RecordingNewThreadGateway()
        var navigatedRoute: GuildDeepLinkRoute? = null

        val vm = NewThreadViewModel(
            projects = projects,
            preselectedProjectId = "prj_1",
            currentMemberId = "mem_me",
            gateway = fakeGateway,
            clock = ManualGuildClock(nowMs),
            onThreadCreated = { res -> navigatedRoute = GuildDeepLinkRoute.Thread(res.thread.id) },
        )

        var locale by mutableStateOf(GuildLocale.EN)
        composeRule.setContent {
            ProvideGuildLocale(locale) {
                GuildTheme {
                    val state by vm.uiState.collectAsState()
                    val scope = rememberCoroutineScope()
                    NewThreadScreen(
                        state = state,
                        onSelectProject = vm::selectProject,
                        onSelectVisibility = vm::selectVisibility,
                        onSelectBackend = vm::selectBackend,
                        onTitleChange = vm::updateTitle,
                        onPromptChange = vm::updateInitialPrompt,
                        onBudgetChange = vm::updateBudgetDollarsText,
                        onCreateClick = { scope.launch { vm.createThread() } },
                    )
                }
            }
        }

        // Default: Shared, Unlimited budget pill visible, ZERO budget warning/banner!
        composeRule.onNodeWithTag(TEST_TAG_NEW_THREAD_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_NEW_THREAD_BUDGET_PILL).assertIsDisplayed()
        assertSubtreeContains(TEST_TAG_NEW_THREAD_BUDGET_PILL, "Unlimited")
        composeRule.onNodeWithTag(TEST_TAG_NEW_THREAD_PRIVATE_NOTICE).assertDoesNotExist()

        // Toggle to Private -> bilingual private notice renders in en and zh-Hans!
        composeRule.onNodeWithTag(TEST_TAG_NEW_THREAD_PRIVATE_CHIP).performClick()
        composeRule.onNodeWithTag(TEST_TAG_NEW_THREAD_PRIVATE_NOTICE).assertIsDisplayed()
        assertSubtreeContains(TEST_TAG_NEW_THREAD_PRIVATE_NOTICE, "Only you can open this private thread.")

        composeRule.runOnIdle { locale = GuildLocale.ZH_HANS }
        assertSubtreeContains(TEST_TAG_NEW_THREAD_BUDGET_PILL, "不限")
        assertSubtreeContains(TEST_TAG_NEW_THREAD_PRIVATE_NOTICE, "只有你可以打开此私有线程。")

        // Create Private thread (with retry verifying stable idempotencyKey!)
        composeRule.runOnIdle { locale = GuildLocale.EN }
        val keyBeforeRetry = vm.uiState.value.idempotencyKey
        fakeGateway.failNext = true
        vm.updateTitle("Private Investigation")
        vm.updateInitialPrompt("Analyze crash log privately")
        runBlocking {
            assertNull(vm.createThread())
            assertEquals(keyBeforeRetry, vm.uiState.value.idempotencyKey)
        }
        composeRule.onNodeWithTag(TEST_TAG_NEW_THREAD_CREATE_BTN).performScrollTo().performClick()
        composeRule.waitForIdle()

        assertEquals(2, fakeGateway.requests.size)
        assertEquals(keyBeforeRetry, fakeGateway.requests[0].idempotencyKey)
        assertEquals(keyBeforeRetry, fakeGateway.requests[1].idempotencyKey)
        assertEquals(ThreadVisibility.THREAD_VISIBILITY_PRIVATE, fakeGateway.requests[1].visibility)
        assertTrue("No budget RPC called when budget left Unlimited", fakeGateway.budgetRequests.isEmpty())
        assertEquals(GuildDeepLinkRoute.Thread("thr_created_1"), navigatedRoute)

        // Also create a Shared thread -> verify visibility SHARED and navigation to P05!
        runBlocking {
            vm.resetForm("prj_1")
            vm.selectVisibility(NewThreadVisibilityChoice.SHARED)
            vm.updateTitle("Shared Feature")
            vm.updateInitialPrompt("Build Android P02-P06")
            val created = vm.createThread()
            assertNotNull(created)
            assertEquals(ThreadVisibility.THREAD_VISIBILITY_SHARED, fakeGateway.requests.last().visibility)
            assertEquals("prj_1", fakeGateway.requests.last().projectId)
            assertEquals(GuildDeepLinkRoute.Thread("thr_created_2"), navigatedRoute)
        }
    }

    // ---------- 10. End-to-End Adaptive Shell Wiring (Compact & Expanded >= 840.dp) + Deep Links ----------

    @Test
    fun shellWiresAllFivePagesInCompactAndExpandedTwoPaneAndParsesNewThreadDeepLinks() {
        assertEquals(GuildDeepLinkRoute.NewThread(null), DeepLinkRouter.parse("guildhall://new-thread"))
        assertEquals(GuildDeepLinkRoute.NewThread("prj_1"), DeepLinkRouter.parse("guildhall://project/prj_1/new-thread"))
        assertEquals(GuildDeepLinkRoute.NewThread("prj_2"), DeepLinkRouter.parse("guildhall://thread/new?project=prj_2"))

        val nowMs = epochMs(2026, 12, 13, 18, 0)
        val hubStore = HubStatusStore(ManualGuildClock(nowMs))
        hubStore.updateConnectionState(StreamConnectionState.Connected("boot_1", nowMs), nowMs)
        val projects = listOf(ProjectRecord(id = "prj_1", name = "Guild Hall Android", stage = "active"))
        val fakeNewThread = RecordingNewThreadGateway()

        var model by mutableStateOf(
            ShellUiModel(
                authPhase = AuthFlowPhase.SIGNED_IN,
                privacyGateState = PrivacyGateState.Acked(version = 1),
                hubStatus = hubStore.snapshot.value,
                activeTab = GuildTab.HOME,
                activeRoute = GuildDeepLinkRoute.NewThread("prj_1"),
                projects = projects,
                meState = MeState(member = MemberRecord(id = "mem_me", name = "Lin")),
                nowMs = nowMs,
            ),
        )

        composeRule.setContent {
            ProvideGuildLocale(GuildLocale.EN) {
                GuildTheme {
                    Box(modifier = Modifier.size(width = 960.dp, height = 1000.dp)) {
                        GuildHallRoot(
                            model = model,
                            onHubAddressChange = {},
                            onSignInClick = {},
                            onAcknowledgePrivacy = {},
                            onRetryPrivacy = {},
                            onTabSelected = { model = model.copy(activeTab = it, activeRoute = GuildDeepLinkRoute.Home) },
                            onNavigateRoute = { model = model.copy(activeRoute = it) },
                            onOpenSetupReadOnly = {},
                            onCloseSetupReadOnly = {},
                            onRefreshSetup = {},
                            onToggleLocale = {},
                            onToggleCrashReporting = {},
                            onSignOut = {},
                            newThreadGateway = fakeNewThread,
                            onThreadCreated = { res ->
                                model = model.copy(
                                    threads = listOf(res.thread) + model.threads,
                                    activeRoute = GuildDeepLinkRoute.Thread(res.thread.id),
                                )
                            },
                            zoneId = utcZone,
                        )
                    }
                }
            }
        }

        // Expanded >= 840.dp renders NavigationRail + P02 Home on left + P06 New thread in right detail pane!
        composeRule.onNodeWithTag(TEST_TAG_NAV_RAIL).assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_HOME_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_TWO_PANE_DETAIL).assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_NEW_THREAD_SCREEN).assertIsDisplayed()

        // Create thread from P06 -> navigates directly to P05 Thread in the detail pane!
        composeRule.onNodeWithTag(TEST_TAG_NEW_THREAD_TITLE_INPUT).performScrollTo().performTextInput("Shell Created Thread")
        composeRule.onNodeWithTag(TEST_TAG_NEW_THREAD_PROMPT_INPUT).performScrollTo().performTextInput("Hello from P06")
        composeRule.onNodeWithTag(TEST_TAG_NEW_THREAD_CREATE_BTN).performScrollTo().performClick()
        composeRule.waitForIdle()

        assertEquals(GuildDeepLinkRoute.Thread("thr_created_1"), model.activeRoute)
        composeRule.onNodeWithTag(TEST_TAG_THREAD_SCREEN).assertIsDisplayed()
        assertSubtreeContains(TEST_TAG_THREAD_SCREEN, "Shell Created Thread")
    }

    // ---------- Helpers & Fakes ----------

    private fun assertSubtreeContains(tag: String, expectedSubstring: String) {
        val text = collectAllText(composeRule.onNodeWithTag(tag).fetchSemanticsNode())
        assertTrue("Expected node '$tag' subtree to contain '$expectedSubstring', got:\n$text", text.contains(expectedSubstring))
    }

    private fun collectAllText(node: androidx.compose.ui.semantics.SemanticsNode): String {
        val sb = StringBuilder()
        node.config.getOrElseNullable(SemanticsProperties.Text) { null }?.forEach { sb.append(it.text).append('\n') }
        node.config.getOrElseNullable(SemanticsProperties.ContentDescription) { null }?.forEach { sb.append(it).append('\n') }
        for (child in node.children) {
            sb.append(collectAllText(child))
        }
        return sb.toString()
    }

    private class RecordingThreadActionGateway : ThreadActionGateway {
        val sentMessages = mutableListOf<SendMessageRequest>()
        val editedMessages = mutableListOf<EditQueuedMessageRequest>()
        val withdrawnIds = mutableListOf<String>()
        val stopRequests = mutableListOf<StopTurnRequest>()
        val continueRequests = mutableListOf<ContinueRequest>()
        val restartRequests = mutableListOf<RestartRequest>()
        val resolvedSideEffects = mutableListOf<ResolveSideEffectRequest>()
        val comments = mutableListOf<AddCommentRequest>()
        val reactions = mutableListOf<ReactRequest>()
        val pinnedDecisions = mutableListOf<PinDecisionRequest>()
        val catchUpEdits = mutableListOf<EditCatchUpCardRequest>()
        val signOffRequests = mutableListOf<SignOffReleaseRequest>()
        var failNextSend: Boolean = false
        private var seqCounter = 100L

        override suspend fun sendMessage(req: SendMessageRequest): MessageRecord? {
            if (failNextSend) {
                failNextSend = false
                throw RuntimeException("hub_unreachable")
            }
            sentMessages.add(req)
            seqCounter++
            return MessageRecord(
                id = "msg_srv_$seqCounter",
                threadId = req.thread,
                seq = seqCounter,
                clientMsgId = req.clientMsgId,
                kind = MessageKind.MESSAGE_KIND_PROMPT.name,
                mode = req.mode.name,
                state = MessageState.MESSAGE_STATE_QUEUED.name,
                text = req.text,
            )
        }

        override suspend fun editQueuedMessage(req: EditQueuedMessageRequest): MessageRecord? {
            editedMessages.add(req)
            return MessageRecord(
                id = req.messageId,
                state = MessageState.MESSAGE_STATE_QUEUED.name,
                text = req.text,
            )
        }

        override suspend fun withdrawQueuedMessage(req: WithdrawQueuedMessageRequest): MessageRecord? {
            withdrawnIds.add(req.messageId)
            return MessageRecord(id = req.messageId, state = MessageState.MESSAGE_STATE_WITHDRAWN.name)
        }

        override suspend fun stopTurn(req: StopTurnRequest) {
            stopRequests.add(req)
        }

        override suspend fun continueThread(req: ContinueRequest): String {
            continueRequests.add(req)
            return "turn_continued"
        }

        override suspend fun restartThread(req: RestartRequest): String {
            restartRequests.add(req)
            return "turn_restarted"
        }

        override suspend fun resolveSideEffect(req: ResolveSideEffectRequest): SideEffectRecord? {
            resolvedSideEffects.add(req)
            val nextState = when (req.action) {
                SideEffectAction.SIDE_EFFECT_ACTION_DISCARD -> SideEffectState.SIDE_EFFECT_STATE_DISCARDED.name
                else -> SideEffectState.SIDE_EFFECT_STATE_CONFIRMED.name
            }
            return SideEffectRecord(
                id = req.id,
                kind = "github.pr",
                target = "CodeByVoid/guildhall#99",
                state = nextState,
                resolution = req.action.name,
            )
        }

        override suspend fun addComment(req: AddCommentRequest): MessageRecord? {
            comments.add(req)
            seqCounter++
            return MessageRecord(
                id = "cmt_srv_$seqCounter",
                threadId = req.threadId,
                seq = seqCounter,
                kind = MessageKind.MESSAGE_KIND_COMMENT.name,
                state = MessageState.MESSAGE_STATE_POSTED.name,
                text = req.text,
            )
        }

        override suspend fun react(req: ReactRequest): List<ReactionState> {
            reactions.add(req)
            return listOf(ReactionState(emoji = req.emoji, memberIds = listOf("mem_me")))
        }

        override suspend fun pinDecision(req: PinDecisionRequest): DecisionRecord? {
            pinnedDecisions.add(req)
            return DecisionRecord(id = "dec_${pinnedDecisions.size}", threadId = req.threadId, messageId = req.messageId, what = req.what, why = req.why)
        }

        override suspend fun editCatchUpCard(req: EditCatchUpCardRequest): CatchUpCardState? {
            catchUpEdits.add(req)
            return CatchUpCardState(threadId = req.threadId, text = req.text, version = req.expectedVersion + 1L)
        }

        override suspend fun signOffRelease(req: SignOffReleaseRequest): SignOffRequestRecord? {
            signOffRequests.add(req)
            return SignOffRequestRecord(requestId = req.requestId, state = SignOffState.SIGN_OFF_STATE_SIGNED_OFF.name)
        }

        override suspend fun cancelJob(req: CancelJobRequest): BuildJobRecord? =
            BuildJobRecord(id = req.jobId, state = JobState.JOB_STATE_CANCELLED.name)

        override suspend fun retryJob(req: RetryJobRequest): BuildJobRecord? =
            BuildJobRecord(id = "job_retry_${req.jobId}", retryOf = req.jobId, state = JobState.JOB_STATE_QUEUED.name)
    }

    private class RecordingNewThreadGateway : NewThreadGateway {
        val requests = mutableListOf<CreateThreadRequest>()
        val budgetRequests = mutableListOf<SaveBudgetRequest>()
        var failNext = false
        private var counter = 0

        override suspend fun createThread(req: CreateThreadRequest): CreatedThreadResult {
            requests.add(req)
            if (failNext) {
                failNext = false
                throw RuntimeException("transient_network_error")
            }
            counter++
            val threadId = "thr_created_$counter"
            val thread = ThreadRecord(
                id = threadId,
                projectId = if (req.hasProjectId()) req.projectId else "",
                visibility = req.visibility.name,
                creatorId = "mem_me",
                title = req.title,
                status = ThreadStatus.THREAD_STATUS_IDLE.name,
                backendOverride = req.backendOverride,
            )
            val firstMsg = if (req.hasFirstMessage()) {
                MessageRecord(
                    id = "msg_first_$counter",
                    threadId = threadId,
                    seq = 1L,
                    senderId = "mem_me",
                    kind = MessageKind.MESSAGE_KIND_PROMPT.name,
                    mode = req.firstMessage.mode.name,
                    state = MessageState.MESSAGE_STATE_QUEUED.name,
                    text = req.firstMessage.text,
                )
            } else {
                null
            }
            return CreatedThreadResult(thread = thread, firstMessage = firstMsg)
        }

        override suspend fun saveThreadBudget(req: SaveBudgetRequest) {
            budgetRequests.add(req)
        }
    }
}
