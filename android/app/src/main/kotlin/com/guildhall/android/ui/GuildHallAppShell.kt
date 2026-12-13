package com.guildhall.android.ui

import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.BoxWithConstraints
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxHeight
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.NavigationBar
import androidx.compose.material3.NavigationBarItem
import androidx.compose.material3.NavigationRail
import androidx.compose.material3.NavigationRailItem
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Surface
import androidx.compose.material3.Switch
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.TopAppBar
import androidx.compose.material3.TopAppBarDefaults
import androidx.compose.material3.VerticalDivider
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.dp
import com.guildhall.android.R
import com.guildhall.android.feature.admin.AdminAuditScreen
import com.guildhall.android.feature.admin.AdminAuditUiState
import com.guildhall.android.feature.admin.AdminHubScreen
import com.guildhall.android.feature.admin.AdminHubTab
import com.guildhall.android.feature.admin.AdminHubUiState
import com.guildhall.android.feature.admin.AdminPeopleScreen
import com.guildhall.android.feature.admin.AdminPeopleTab
import com.guildhall.android.feature.admin.AdminPeopleUiState
import com.guildhall.android.feature.admin.DeterministicEmergencyBiometricAuthenticator
import com.guildhall.android.feature.admin.EmergencyAdminGateway
import com.guildhall.android.feature.admin.EmergencyBiometricAuthenticator
import com.guildhall.android.feature.admin.EmergencyConfirm
import com.guildhall.android.feature.analytics.TeamDashboardTodayScreen
import com.guildhall.android.feature.analytics.TeamDashboardUiState
import com.guildhall.android.feature.analytics.TeamDrilldownScreen
import com.guildhall.android.feature.analytics.TeamDrilldownUiState
import com.guildhall.android.feature.board.BacklogItemScreen
import com.guildhall.android.feature.board.BacklogItemUiState
import com.guildhall.android.feature.board.BoardCardUiItem
import com.guildhall.android.feature.board.ProjectBoardScreen
import com.guildhall.android.feature.board.ProjectBoardUiState
import com.guildhall.android.feature.home.HomeScreen
import com.guildhall.android.feature.home.HomeViewModel
import com.guildhall.android.feature.inbox.InboxScreen
import com.guildhall.android.feature.inbox.InboxUiState
import com.guildhall.android.feature.inbox.NotificationsScreen
import com.guildhall.android.feature.inbox.NotificationsUiState
import com.guildhall.android.feature.newthread.CreatedThreadResult
import com.guildhall.android.feature.newthread.NewThreadGateway
import com.guildhall.android.feature.newthread.NewThreadScreen
import com.guildhall.android.feature.newthread.NewThreadViewModel
import com.guildhall.android.feature.phase3.AutomationBuilderReadOnlyScreen
import com.guildhall.android.feature.phase3.AutomationBuilderUiState
import com.guildhall.android.feature.phase3.AutomationUiItem
import com.guildhall.android.feature.phase3.AutomationsScreen
import com.guildhall.android.feature.phase3.AutomationsUiState
import com.guildhall.android.feature.phase3.LibraryScreen
import com.guildhall.android.feature.phase3.LibraryUiState
import com.guildhall.android.feature.phase3.StageArchiveScreen
import com.guildhall.android.feature.phase3.StageArchiveUiState
import com.guildhall.android.feature.projects.ProjectBranchLockItem
import com.guildhall.android.feature.projects.ProjectOverviewGateway
import com.guildhall.android.feature.projects.ProjectOverviewScreen
import com.guildhall.android.feature.projects.ProjectOverviewViewModel
import com.guildhall.android.feature.projects.ProjectPullRequestItem
import com.guildhall.android.feature.projects.ProjectsScreen
import com.guildhall.android.feature.projects.ProjectsViewModel
import com.guildhall.android.feature.reports.DailyLogAndUpdatesScreen
import com.guildhall.android.feature.reports.DailyLogUiState
import com.guildhall.android.feature.reports.MorningBriefScreen
import com.guildhall.android.feature.reports.MorningBriefUiState
import com.guildhall.android.feature.reports.UsageLedgerScreen
import com.guildhall.android.feature.reports.UsageLedgerUiState
import com.guildhall.android.feature.runs.BuildWorkspaceScreen
import com.guildhall.android.feature.runs.BuildWorkspaceUiState
import com.guildhall.android.feature.runs.RunDetailScreen
import com.guildhall.android.feature.runs.RunDetailUiState
import com.guildhall.android.feature.runs.RunSummaryUiItem
import com.guildhall.android.feature.runs.RunsHistoryScreen
import com.guildhall.android.feature.runs.RunsHistoryUiState
import com.guildhall.android.feature.search.SearchScreen
import com.guildhall.android.feature.search.SearchUiState
import com.guildhall.android.feature.settings.GuildThemePreference
import com.guildhall.android.feature.settings.SettingsScreen
import com.guildhall.android.feature.settings.SettingsUiState
import com.guildhall.android.feature.thread.ThreadActionGateway
import com.guildhall.android.feature.thread.ThreadScreen
import com.guildhall.android.feature.thread.ThreadViewModel
import com.guildhall.core.model.BacklogItemRecord
import com.guildhall.core.model.HubStatusState
import com.guildhall.core.data.diagnostics.CrashReportingPolicy
import com.guildhall.core.data.outbox.OutboxManager
import com.guildhall.core.data.reducers.InboxProjection
import com.guildhall.core.data.stores.HubStatusUiSnapshot
import com.guildhall.core.data.stores.PrivacyGateState
import com.guildhall.core.data.stores.SetupReadOnlyState
import com.guildhall.core.designsystem.DesktopOnlyBanner
import com.guildhall.core.designsystem.GuildBadgeTone
import com.guildhall.core.designsystem.GuildCard
import com.guildhall.core.designsystem.GuildEmptyState
import com.guildhall.core.designsystem.GuildIcon
import com.guildhall.core.designsystem.GuildIconImage
import com.guildhall.core.designsystem.GuildRadii
import com.guildhall.core.designsystem.GuildSpacing
import com.guildhall.core.designsystem.GuildStatusPill
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.l10n.GuildLocale
import com.guildhall.core.l10n.LocalGuildLocale
import com.guildhall.core.l10n.guildString
import com.guildhall.core.model.BuildJobRecord
import com.guildhall.core.model.BuildqState
import com.guildhall.core.model.MeState
import com.guildhall.core.model.ProjectRecord
import com.guildhall.core.model.SideEffectRecord
import com.guildhall.core.model.StreamTopic
import com.guildhall.core.model.ThreadRecord
import com.guildhall.core.model.ThreadState
import com.guildhall.core.net.GuildDeepLinkRoute
import kotlinx.coroutines.launch
import java.time.ZoneId
import com.guildhall.core.l10n.R as L10nR

const val TEST_TAG_BOTTOM_NAV = "guild_bottom_nav"
const val TEST_TAG_NAV_RAIL = "guild_nav_rail"
const val TEST_TAG_TWO_PANE_DETAIL = "guild_two_pane_detail"
const val TEST_TAG_SHELL_ROOT = "guild_shell_root"
const val TEST_TAG_DEEP_LINK_VIEW = "guild_deep_link_view"

/**
 * Five mobile primary destinations (Dev Plan §10.2, §10.4, Master Plan C31, WP-210):
 * Home · Projects · Inbox · Runs · Me
 */
enum class GuildTab(val icon: GuildIcon) {
    HOME(GuildIcon.HOME),
    PROJECTS(GuildIcon.PROJECTS),
    INBOX(GuildIcon.INBOX),
    RUNS(GuildIcon.RUNS),
    ME(GuildIcon.SETTINGS),
}

enum class AuthFlowPhase {
    SIGNED_OUT,
    SIGNED_IN,
}

data class ShellUiModel(
    val authPhase: AuthFlowPhase = AuthFlowPhase.SIGNED_OUT,
    val signInState: SignInUiState = SignInUiState(),
    val privacyGateState: PrivacyGateState = PrivacyGateState.Unknown,
    val showSetupReadOnly: Boolean = false,
    val setupState: SetupReadOnlyState = SetupReadOnlyState(),
    val hubStatus: HubStatusUiSnapshot = HubStatusUiSnapshot(),
    val activeTab: GuildTab = GuildTab.HOME,
    val activeRoute: GuildDeepLinkRoute = GuildDeepLinkRoute.Home,
    val locale: GuildLocale = GuildLocale.EN,
    val themePreference: GuildThemePreference = GuildThemePreference.SYSTEM,
    val isHubOnline: Boolean = true,
    val crashPolicy: CrashReportingPolicy = CrashReportingPolicy(),
    val pendingOutboxCount: Int = 0,
    val meState: MeState = MeState(),
    val buildqState: BuildqState = BuildqState(),
    val projects: List<ProjectRecord> = emptyList(),
    val threads: List<ThreadRecord> = emptyList(),
    val jobs: List<BuildJobRecord> = emptyList(),
    val threadStates: Map<String, ThreadState> = emptyMap(),
    val projectLocks: Map<String, List<ProjectBranchLockItem>> = emptyMap(),
    val projectPrs: Map<String, List<ProjectPullRequestItem>> = emptyMap(),
    val jobLogTails: Map<String, String> = emptyMap(),
    val sideEffects: List<SideEffectRecord> = emptyList(),
    val runDetails: Map<String, RunDetailUiState> = emptyMap(),
    val runsHistory: RunsHistoryUiState = RunsHistoryUiState(),
    val buildWorkspaces: Map<String, BuildWorkspaceUiState> = emptyMap(),
    val inboxState: InboxUiState? = null,
    val notificationsState: NotificationsUiState = NotificationsUiState(),
    val searchState: SearchUiState = SearchUiState(),
    val boardCardsByProject: Map<String, List<BoardCardUiItem>> = emptyMap(),
    val backlogItems: Map<String, BacklogItemUiState> = emptyMap(),
    val teamDashboardState: TeamDashboardUiState = TeamDashboardUiState(),
    val teamDrilldownState: TeamDrilldownUiState? = null,
    val settingsState: SettingsUiState? = null,
    val adminHubState: AdminHubUiState? = null,
    val adminPeopleState: AdminPeopleUiState = AdminPeopleUiState(),
    val adminAuditState: AdminAuditUiState = AdminAuditUiState(),
    val morningBriefState: MorningBriefUiState = MorningBriefUiState(date = ""),
    val usageLedgerState: UsageLedgerUiState = UsageLedgerUiState(),
    val dailyLogState: DailyLogUiState = DailyLogUiState(date = ""),
    val automationsState: AutomationsUiState = AutomationsUiState(),
    val automationBuilders: Map<String, AutomationBuilderUiState> = emptyMap(),
    val libraryState: LibraryUiState = LibraryUiState(),
    val stageArchivesByProject: Map<String, StageArchiveUiState> = emptyMap(),
    val nowMs: Long = System.currentTimeMillis(),
)

/**
 * Top-level root composable enforcing the exact V6 gating order:
 * 1. P28 First-run setup (read-only) when explicitly opened (`guildhall://setup` or from P01/Me)
 * 2. P01 Sign in when signed out
 * 3. V6 Mandatory Privacy Notice Gate BEFORE Home whenever `!PrivacyGateState.Acked`
 * 4. Adaptive Material 3 Shell (Compact BottomNav vs Expanded >= 840.dp NavigationRail two-pane)
 */
@Composable
fun GuildHallRoot(
    model: ShellUiModel,
    onHubAddressChange: (String) -> Unit,
    onSignInClick: () -> Unit,
    onAcknowledgePrivacy: () -> Unit,
    onRetryPrivacy: () -> Unit,
    onTabSelected: (GuildTab) -> Unit,
    onNavigateRoute: (GuildDeepLinkRoute) -> Unit,
    onOpenSetupReadOnly: () -> Unit,
    onCloseSetupReadOnly: () -> Unit,
    onRefreshSetup: () -> Unit,
    onToggleLocale: (GuildLocale) -> Unit,
    onToggleCrashReporting: (Boolean) -> Unit,
    onSignOut: () -> Unit,
    modifier: Modifier = Modifier,
    forcedWidthDp: Dp? = null,
    onSelectTheme: (GuildThemePreference) -> Unit = {},
    threadGateway: ThreadActionGateway? = null,
    newThreadGateway: NewThreadGateway? = null,
    projectOverviewGateway: ProjectOverviewGateway? = null,
    emergencyAuthenticator: EmergencyBiometricAuthenticator? = null,
    emergencyAdminGateway: EmergencyAdminGateway? = null,
    outboxManager: OutboxManager? = null,
    onThreadCreated: (CreatedThreadResult) -> Unit = { res ->
        onNavigateRoute(GuildDeepLinkRoute.Thread(res.thread.id))
    },
    onCancelJob: (String) -> Unit = {},
    zoneId: ZoneId = ZoneId.systemDefault(),
) {
    when {
        model.showSetupReadOnly || model.activeRoute == GuildDeepLinkRoute.Setup -> {
            SetupReadOnlyScreen(
                state = model.setupState,
                onRefresh = onRefreshSetup,
                onBack = onCloseSetupReadOnly,
                modifier = modifier,
            )
        }

        model.authPhase != AuthFlowPhase.SIGNED_IN -> {
            SignInScreen(
                state = model.signInState,
                onHubAddressChange = onHubAddressChange,
                onSignInClick = onSignInClick,
                onOpenSetupProgress = onOpenSetupReadOnly,
                onToggleLocale = onToggleLocale,
                modifier = modifier,
            )
        }

        model.privacyGateState !is PrivacyGateState.Acked -> {
            PrivacyNoticeGateScreen(
                state = model.privacyGateState,
                onAcknowledge = onAcknowledgePrivacy,
                onRetry = onRetryPrivacy,
                modifier = modifier,
            )
        }

        else -> {
            GuildHallAdaptiveShell(
                model = model,
                onTabSelected = onTabSelected,
                onNavigateRoute = onNavigateRoute,
                onOpenSetupReadOnly = onOpenSetupReadOnly,
                onToggleLocale = onToggleLocale,
                onToggleCrashReporting = onToggleCrashReporting,
                onSignOut = onSignOut,
                modifier = modifier,
                forcedWidthDp = forcedWidthDp,
                onSelectTheme = onSelectTheme,
                threadGateway = threadGateway,
                newThreadGateway = newThreadGateway,
                projectOverviewGateway = projectOverviewGateway,
                emergencyAuthenticator = emergencyAuthenticator,
                emergencyAdminGateway = emergencyAdminGateway,
                outboxManager = outboxManager,
                onThreadCreated = onThreadCreated,
                onCancelJob = onCancelJob,
                zoneId = zoneId,
            )
        }
    }
}

/**
 * Adaptive Material 3 shell (Dev Plan §10.2, §10.4, Master Plan C31, WP-210, WP-211):
 * - `< 840.dp`: Bottom Navigation (`Home · Projects · Inbox · Runs · Me`) + single pane.
 * - `>= 840.dp`: `NavigationRail` + two-pane master/detail layout.
 * - Global header `HubStatusIndicator` (hidden while healthy; tap opens [HubStatusSheet]).
 */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun GuildHallAdaptiveShell(
    model: ShellUiModel,
    onTabSelected: (GuildTab) -> Unit,
    onNavigateRoute: (GuildDeepLinkRoute) -> Unit,
    onOpenSetupReadOnly: () -> Unit,
    onToggleLocale: (GuildLocale) -> Unit,
    onToggleCrashReporting: (Boolean) -> Unit,
    onSignOut: () -> Unit,
    modifier: Modifier = Modifier,
    forcedWidthDp: Dp? = null,
    onSelectTheme: (GuildThemePreference) -> Unit = {},
    threadGateway: ThreadActionGateway? = null,
    newThreadGateway: NewThreadGateway? = null,
    projectOverviewGateway: ProjectOverviewGateway? = null,
    emergencyAuthenticator: EmergencyBiometricAuthenticator? = null,
    emergencyAdminGateway: EmergencyAdminGateway? = null,
    outboxManager: OutboxManager? = null,
    onThreadCreated: (CreatedThreadResult) -> Unit = { res ->
        onNavigateRoute(GuildDeepLinkRoute.Thread(res.thread.id))
    },
    onCancelJob: (String) -> Unit = {},
    zoneId: ZoneId = ZoneId.systemDefault(),
) {
    var showHubStatusSheet by remember { mutableStateOf(false) }

    if (showHubStatusSheet && model.hubStatus.indicator.visible) {
        HubStatusSheet(
            snapshot = model.hubStatus,
            nowMs = model.nowMs,
            onDismiss = { showHubStatusSheet = false },
        )
    }

    BoxWithConstraints(
        modifier = modifier
            .testTag(TEST_TAG_SHELL_ROOT)
            .fillMaxSize(),
    ) {
        val effectiveWidth = forcedWidthDp ?: maxWidth
        val isExpanded = effectiveWidth >= EXPANDED_BREAKPOINT_DP
        val colors = GuildTheme.colors

        if (isExpanded) {
            Row(modifier = Modifier.fillMaxSize()) {
                NavigationRail(
                    modifier = Modifier
                        .testTag(TEST_TAG_NAV_RAIL)
                        .fillMaxHeight(),
                    containerColor = colors.surfacePrimary,
                    header = {
                        GuildIconImage(
                            icon = GuildIcon.GUILD_MARK,
                            contentDescription = guildString(L10nR.string.common__app_name),
                            modifier = Modifier
                                .padding(vertical = GuildSpacing.S3)
                                .size(GuildSpacing.S6),
                            tint = colors.brandPrimary,
                        )
                    },
                ) {
                    for (tab in GuildTab.entries) {
                        val label = tabLabel(tab)
                        NavigationRailItem(
                            selected = model.activeTab == tab,
                            onClick = { onTabSelected(tab) },
                            icon = {
                                GuildIconImage(
                                    icon = tab.icon,
                                    contentDescription = label,
                                    modifier = Modifier.size(GuildSpacing.S5),
                                )
                            },
                            label = {
                                Text(
                                    text = label,
                                    style = GuildTheme.typography.micro,
                                    maxLines = 1,
                                    overflow = TextOverflow.Ellipsis,
                                )
                            },
                        )
                    }
                }
                VerticalDivider(color = colors.borderDefault)
                Column(modifier = Modifier.weight(1f).fillMaxHeight()) {
                    ShellTopBar(
                        title = routeOrTabTitle(model.activeRoute, model.activeTab),
                        hubStatus = model.hubStatus,
                        pendingOutboxCount = model.pendingOutboxCount,
                        onOpenHubStatus = { showHubStatusSheet = true },
                    )
                    Row(modifier = Modifier.weight(1f).fillMaxWidth()) {
                        Box(
                            modifier = Modifier
                                .width(340.dp)
                                .fillMaxHeight(),
                        ) {
                            PrimaryTabContent(
                                model = model,
                                onTabSelected = onTabSelected,
                                onNavigateRoute = onNavigateRoute,
                                onOpenSetupReadOnly = onOpenSetupReadOnly,
                                onToggleLocale = onToggleLocale,
                                onToggleCrashReporting = onToggleCrashReporting,
                                onSignOut = onSignOut,
                                onCancelJob = onCancelJob,
                                zoneId = zoneId,
                            )
                        }
                        VerticalDivider(color = colors.borderDefault)
                        Box(
                            modifier = Modifier
                                .testTag(TEST_TAG_TWO_PANE_DETAIL)
                                .weight(1f)
                                .fillMaxHeight(),
                        ) {
                            DetailPaneContent(
                                model = model,
                                onClearRoute = { onTabSelected(model.activeTab) },
                                onNavigateRoute = onNavigateRoute,
                                onOpenSetupReadOnly = onOpenSetupReadOnly,
                                onToggleLocale = onToggleLocale,
                                onSelectTheme = onSelectTheme,
                                onToggleCrashReporting = onToggleCrashReporting,
                                threadGateway = threadGateway,
                                newThreadGateway = newThreadGateway,
                                projectOverviewGateway = projectOverviewGateway,
                                emergencyAuthenticator = emergencyAuthenticator,
                                emergencyAdminGateway = emergencyAdminGateway,
                                outboxManager = outboxManager,
                                onThreadCreated = onThreadCreated,
                                onCancelJob = onCancelJob,
                                zoneId = zoneId,
                            )
                        }
                    }
                }
            }
        } else {
            Scaffold(
                containerColor = colors.surfaceCanvas,
                topBar = {
                    ShellTopBar(
                        title = routeOrTabTitle(model.activeRoute, model.activeTab),
                        hubStatus = model.hubStatus,
                        pendingOutboxCount = model.pendingOutboxCount,
                        onOpenHubStatus = { showHubStatusSheet = true },
                    )
                },
                bottomBar = {
                    NavigationBar(
                        modifier = Modifier.testTag(TEST_TAG_BOTTOM_NAV),
                        containerColor = colors.surfacePrimary,
                    ) {
                        for (tab in GuildTab.entries) {
                            val label = tabLabel(tab)
                            NavigationBarItem(
                                selected = model.activeTab == tab,
                                onClick = { onTabSelected(tab) },
                                icon = {
                                    GuildIconImage(
                                        icon = tab.icon,
                                        contentDescription = label,
                                        modifier = Modifier.size(GuildSpacing.S5),
                                    )
                                },
                                label = {
                                    Text(
                                        text = label,
                                        style = GuildTheme.typography.micro,
                                        maxLines = 1,
                                        overflow = TextOverflow.Ellipsis,
                                    )
                                },
                            )
                        }
                    }
                },
            ) { innerPadding ->
                Box(
                    modifier = Modifier
                        .fillMaxSize()
                        .padding(innerPadding),
                ) {
                    if (isDeepLinkDetailRoute(model.activeRoute)) {
                        DetailPaneContent(
                            model = model,
                            onClearRoute = { onTabSelected(model.activeTab) },
                            onNavigateRoute = onNavigateRoute,
                            onOpenSetupReadOnly = onOpenSetupReadOnly,
                            onToggleLocale = onToggleLocale,
                            onSelectTheme = onSelectTheme,
                            onToggleCrashReporting = onToggleCrashReporting,
                            threadGateway = threadGateway,
                            newThreadGateway = newThreadGateway,
                            projectOverviewGateway = projectOverviewGateway,
                            emergencyAuthenticator = emergencyAuthenticator,
                            emergencyAdminGateway = emergencyAdminGateway,
                            outboxManager = outboxManager,
                            onThreadCreated = onThreadCreated,
                            onCancelJob = onCancelJob,
                            zoneId = zoneId,
                        )
                    } else {
                        PrimaryTabContent(
                            model = model,
                            onTabSelected = onTabSelected,
                            onNavigateRoute = onNavigateRoute,
                            onOpenSetupReadOnly = onOpenSetupReadOnly,
                            onToggleLocale = onToggleLocale,
                            onToggleCrashReporting = onToggleCrashReporting,
                            onSignOut = onSignOut,
                            onCancelJob = onCancelJob,
                            zoneId = zoneId,
                        )
                    }
                }
            }
        }
    }
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun ShellTopBar(
    title: String,
    hubStatus: HubStatusUiSnapshot,
    pendingOutboxCount: Int,
    onOpenHubStatus: () -> Unit,
) {
    val colors = GuildTheme.colors
    TopAppBar(
        title = {
            Text(
                text = title,
                style = GuildTheme.typography.title,
                color = colors.textPrimary,
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
            )
        },
        actions = {
            if (pendingOutboxCount > 0) {
                GuildStatusPill(
                    label = guildString(R.string.outbox_pending_count, pendingOutboxCount),
                    tone = GuildBadgeTone.WARNING,
                    icon = GuildIcon.CLOCK_ETA,
                    modifier = Modifier.padding(end = GuildSpacing.S2),
                )
            }
            HubStatusIndicator(
                snapshot = hubStatus,
                onClick = onOpenHubStatus,
                modifier = Modifier.padding(end = GuildSpacing.S3),
            )
        },
        colors = TopAppBarDefaults.topAppBarColors(
            containerColor = colors.surfacePrimary,
        ),
    )
}

@Composable
private fun PrimaryTabContent(
    model: ShellUiModel,
    onTabSelected: (GuildTab) -> Unit,
    onNavigateRoute: (GuildDeepLinkRoute) -> Unit,
    onOpenSetupReadOnly: () -> Unit,
    onToggleLocale: (GuildLocale) -> Unit,
    onToggleCrashReporting: (Boolean) -> Unit,
    onSignOut: () -> Unit,
    onCancelJob: (String) -> Unit,
    zoneId: ZoneId,
) {
    when (model.activeTab) {
        GuildTab.HOME -> HomeTabScreen(
            model = model,
            onTabSelected = onTabSelected,
            onNavigateRoute = onNavigateRoute,
            onCancelJob = onCancelJob,
            zoneId = zoneId,
        )
        GuildTab.PROJECTS -> ProjectsTabScreen(
            model = model,
            onNavigateRoute = onNavigateRoute,
        )
        GuildTab.INBOX -> InboxTabScreen(
            model = model,
            onNavigateRoute = onNavigateRoute,
            zoneId = zoneId,
        )
        GuildTab.RUNS -> RunsTabScreen(
            model = model,
            onNavigateRoute = onNavigateRoute,
            onCancelJob = onCancelJob,
            zoneId = zoneId,
        )
        GuildTab.ME -> MeTabScreen(
            model = model,
            onOpenSetupReadOnly = onOpenSetupReadOnly,
            onToggleLocale = onToggleLocale,
            onToggleCrashReporting = onToggleCrashReporting,
            onNavigateRoute = onNavigateRoute,
            onSignOut = onSignOut,
        )
    }
}

@Composable
private fun HomeTabScreen(
    model: ShellUiModel,
    onTabSelected: (GuildTab) -> Unit,
    onNavigateRoute: (GuildDeepLinkRoute) -> Unit,
    onCancelJob: (String) -> Unit,
    zoneId: ZoneId,
) {
    val homeVm = remember(zoneId) { HomeViewModel(zoneId = zoneId) }
    homeVm.updateSources(
        meState = model.meState,
        buildqState = model.buildqState,
        hubStatus = model.hubStatus.status,
        projects = model.projects,
        threads = model.threads,
        jobs = model.jobs,
        locale = model.locale,
        nowMs = model.nowMs,
    )
    val state by homeVm.uiState.collectAsState()
    HomeScreen(
        state = state,
        onSelectFilter = homeVm::setThreadFilter,
        onNavigateRoute = onNavigateRoute,
        onOpenProjectsTab = { onTabSelected(GuildTab.PROJECTS) },
        onOpenInboxTab = { onTabSelected(GuildTab.INBOX) },
        onOpenRunsTab = { onTabSelected(GuildTab.RUNS) },
        onCancelJob = onCancelJob,
        zoneId = zoneId,
    )
}

@Composable
private fun ProjectsTabScreen(
    model: ShellUiModel,
    onNavigateRoute: (GuildDeepLinkRoute) -> Unit,
) {
    val projectsVm = remember { ProjectsViewModel() }
    val prCounts = remember(model.projectPrs) { model.projectPrs.mapValues { it.value.size } }
    projectsVm.updateSources(
        projects = model.projects,
        threads = model.threads,
        jobs = model.jobs,
        openPrCountsByProject = prCounts,
        sideEffects = model.sideEffects,
        currentMemberId = model.meState.member?.id.orEmpty(),
    )
    val state by projectsVm.uiState.collectAsState()
    ProjectsScreen(
        state = state,
        onSearchQueryChange = projectsVm::setSearchQuery,
        onStatusFilterChange = projectsVm::setStatusFilter,
        onDepartmentFilterChange = projectsVm::setDepartmentFilter,
        onNavigateRoute = onNavigateRoute,
    )
}

@Composable
private fun InboxTabScreen(
    model: ShellUiModel,
    onNavigateRoute: (GuildDeepLinkRoute) -> Unit,
    zoneId: ZoneId,
) {
    val inbox = InboxProjection.from(model.meState)
    val state = model.inboxState ?: InboxUiState(
        currentMemberId = model.meState.member?.id.orEmpty(),
        notifications = inbox.notifications,
        routedAlerts = inbox.routedAlerts,
        pendingSignoffs = inbox.pendingSignoffs,
        pendingOwnershipTransfers = listOfNotNull(model.meState.pendingTransfer),
        nowMs = model.nowMs,
    )
    InboxScreen(
        state = state,
        onNavigateRoute = onNavigateRoute,
        zoneId = zoneId,
    )
}

@Composable
private fun RunsTabScreen(
    model: ShellUiModel,
    onNavigateRoute: (GuildDeepLinkRoute) -> Unit,
    onCancelJob: (String) -> Unit,
    zoneId: ZoneId,
) {
    val historyState = model.runsHistory.copy(
        queueJobs = if (model.runsHistory.queueJobs.isNotEmpty()) model.runsHistory.queueJobs else model.jobs,
        currentMemberId = model.meState.member?.id.orEmpty(),
        window = model.hubStatus.status?.window,
        queueManualWindow = model.buildqState.status?.manualWindow,
        nowMs = model.nowMs,
    )
    RunsHistoryScreen(
        state = historyState,
        onOpenRun = { id -> onNavigateRoute(GuildDeepLinkRoute.Run(id)) },
        onOpenJob = { id -> onNavigateRoute(GuildDeepLinkRoute.Job(id)) },
        onCancelJob = onCancelJob,
        zoneId = zoneId,
    )
}

@Composable
private fun MeTabScreen(
    model: ShellUiModel,
    onOpenSetupReadOnly: () -> Unit,
    onToggleLocale: (GuildLocale) -> Unit,
    onToggleCrashReporting: (Boolean) -> Unit,
    onNavigateRoute: (GuildDeepLinkRoute) -> Unit,
    onSignOut: () -> Unit,
) {
    val colors = GuildTheme.colors
    val locale = LocalGuildLocale.current

    LazyColumn(
        modifier = Modifier.fillMaxSize(),
        contentPadding = PaddingValues(GuildSpacing.S4),
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        item(key = "workspace_nav_card") {
            GuildCard {
                Text(
                    text = guildString(R.string.me_nav_workspace),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S1))
                listOf(
                    L10nR.string.page__p16__title to GuildDeepLinkRoute.Search(),
                    L10nR.string.page__p30__title to GuildDeepLinkRoute.Notifications,
                    L10nR.string.page__p23__title to GuildDeepLinkRoute.Brief(),
                    L10nR.string.page__p24__title to GuildDeepLinkRoute.UsageLedger,
                    L10nR.string.page__p25__title to GuildDeepLinkRoute.DailyLog(),
                    L10nR.string.page__p14__title to GuildDeepLinkRoute.TeamDashboard,
                    L10nR.string.page__p10__title to GuildDeepLinkRoute.Automations(),
                    L10nR.string.page__p13__title to GuildDeepLinkRoute.Library(),
                    L10nR.string.page__p26__title to GuildDeepLinkRoute.StageArchive(),
                    L10nR.string.page__p17__title to GuildDeepLinkRoute.Settings,
                ).forEach { (titleRes, route) ->
                    TextButton(
                        onClick = { onNavigateRoute(route) },
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(text = guildString(titleRes), style = GuildTheme.typography.label)
                    }
                }
            }
        }

        item(key = "admin_nav_card") {
            GuildCard {
                Text(
                    text = guildString(R.string.me_nav_admin),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S1))
                listOf(
                    L10nR.string.page__p18__title to GuildDeepLinkRoute.AdminHub(),
                    L10nR.string.page__p19__title to GuildDeepLinkRoute.AdminPeople(),
                    L10nR.string.page__p20__title to GuildDeepLinkRoute.AdminAudit,
                ).forEach { (titleRes, route) ->
                    TextButton(
                        onClick = { onNavigateRoute(route) },
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(text = guildString(titleRes), style = GuildTheme.typography.label)
                    }
                }
            }
        }

        item(key = "language_card") {
            GuildCard {
                Text(
                    text = guildString(L10nR.string.settings__language__title),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                Row(horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                    OutlinedButton(
                        onClick = { onToggleLocale(GuildLocale.EN) },
                        shape = GuildRadii.ButtonShape,
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(
                            text = guildString(L10nR.string.settings__language__en),
                            style = GuildTheme.typography.label,
                            color = if (locale == GuildLocale.EN) colors.brandPrimary else colors.textSecondary,
                        )
                    }
                    OutlinedButton(
                        onClick = { onToggleLocale(GuildLocale.ZH_HANS) },
                        shape = GuildRadii.ButtonShape,
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(
                            text = guildString(L10nR.string.settings__language__zh_hans),
                            style = GuildTheme.typography.label,
                            color = if (locale == GuildLocale.ZH_HANS) colors.brandPrimary else colors.textSecondary,
                        )
                    }
                }
            }
        }

        item(key = "privacy_diagnostics_card") {
            GuildCard {
                Text(
                    text = guildString(L10nR.string.settings__privacy__title),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    horizontalArrangement = Arrangement.SpaceBetween,
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Text(
                        text = guildString(L10nR.string.settings__privacy__crash_switch),
                        style = GuildTheme.typography.bodyCompact,
                        color = colors.textPrimary,
                        modifier = Modifier.weight(1f),
                    )
                    Switch(
                        checked = model.crashPolicy.memberEnabled && model.crashPolicy.adminEnabled,
                        enabled = model.crashPolicy.adminEnabled,
                        onCheckedChange = onToggleCrashReporting,
                    )
                }
                if (!model.crashPolicy.adminEnabled) {
                    Spacer(modifier = Modifier.height(GuildSpacing.S1))
                    Text(
                        text = guildString(L10nR.string.settings__privacy__crash_disabled),
                        style = GuildTheme.typography.caption,
                        color = colors.textMuted,
                    )
                }
                HorizontalDivider(
                    modifier = Modifier.padding(vertical = GuildSpacing.S2),
                    color = colors.borderSubtle,
                )
                TextButton(
                    onClick = { onNavigateRoute(GuildDeepLinkRoute.SettingsPrivacy) },
                    modifier = Modifier.heightIn(min = 48.dp),
                ) {
                    Text(
                        text = guildString(L10nR.string.settings__privacy__card),
                        style = GuildTheme.typography.label,
                    )
                }
            }
        }

        item(key = "setup_progress_card") {
            GuildCard {
                Text(
                    text = guildString(L10nR.string.page__p28__title),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S1))
                Text(
                    text = guildString(L10nR.string.setup__desktop_only),
                    style = GuildTheme.typography.bodyCompact,
                    color = colors.textSecondary,
                )
                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                OutlinedButton(
                    onClick = onOpenSetupReadOnly,
                    shape = GuildRadii.ButtonShape,
                    modifier = Modifier.heightIn(min = 48.dp),
                ) {
                    Text(
                        text = guildString(R.string.setup_view_progress),
                        style = GuildTheme.typography.label,
                    )
                }
            }
        }

        item(key = "sign_out") {
            OutlinedButton(
                onClick = onSignOut,
                shape = GuildRadii.ButtonShape,
                modifier = Modifier
                    .fillMaxWidth()
                    .heightIn(min = 48.dp),
            ) {
                Text(
                    text = guildString(R.string.sign_out),
                    style = GuildTheme.typography.label,
                    color = colors.statusCritical,
                )
            }
        }
    }
}

@Composable
private fun DetailPaneContent(
    model: ShellUiModel,
    onClearRoute: () -> Unit,
    onNavigateRoute: (GuildDeepLinkRoute) -> Unit,
    onOpenSetupReadOnly: () -> Unit,
    onToggleLocale: (GuildLocale) -> Unit,
    onSelectTheme: (GuildThemePreference) -> Unit,
    onToggleCrashReporting: (Boolean) -> Unit,
    threadGateway: ThreadActionGateway?,
    newThreadGateway: NewThreadGateway?,
    projectOverviewGateway: ProjectOverviewGateway?,
    emergencyAuthenticator: EmergencyBiometricAuthenticator?,
    emergencyAdminGateway: EmergencyAdminGateway?,
    outboxManager: OutboxManager?,
    onThreadCreated: (CreatedThreadResult) -> Unit,
    onCancelJob: (String) -> Unit,
    zoneId: ZoneId,
) {
    val colors = GuildTheme.colors
    val coroutineScope = rememberCoroutineScope()

    Surface(
        modifier = Modifier
            .testTag(TEST_TAG_DEEP_LINK_VIEW)
            .fillMaxSize(),
        color = colors.surfaceCanvas,
    ) {
        when (val route = model.activeRoute) {
            is GuildDeepLinkRoute.Thread -> {
                val baseThreadState = model.threadStates[route.id] ?: run {
                    val thr = model.threads.firstOrNull { it.id == route.id }
                        ?: model.meState.myThreads.firstOrNull { it.id == route.id }
                    ThreadState(
                        topic = StreamTopic.thread(route.id),
                        thread = thr,
                        jobs = model.jobs.filter { it.threadId == route.id },
                    )
                }
                val threadVm = remember(route.id, threadGateway, outboxManager, zoneId) {
                    ThreadViewModel(
                        threadId = route.id,
                        currentMemberId = model.meState.member?.id.orEmpty(),
                        gateway = threadGateway,
                        outboxManager = outboxManager,
                        zoneId = zoneId,
                        initialThreadState = baseThreadState,
                        initialHighlightSeq = route.seq,
                    )
                }
                LaunchedEffect(route.id, baseThreadState) {
                    threadVm.setThreadState(baseThreadState, model.nowMs)
                }
                LaunchedEffect(route.seq) {
                    threadVm.jumpToSeq(route.seq)
                }
                threadVm.updateEnvironment(
                    hubStatus = model.hubStatus.status,
                    queueManualWindow = model.buildqState.status?.manualWindow,
                    locale = model.locale,
                    jobLogTails = model.jobLogTails,
                    nowMs = model.nowMs,
                )
                val threadUi by threadVm.uiState.collectAsState()
                ThreadScreen(
                    state = threadUi,
                    onComposerTextChange = threadVm::updateComposerText,
                    onComposerModeChange = threadVm::setComposerMode,
                    onSendClick = { coroutineScope.launch { threadVm.submitComposer() } },
                    onStopClick = { coroutineScope.launch { threadVm.stopRunningTurn() } },
                    onContinueNoteChange = threadVm::updateContinueNote,
                    onContinueClick = { coroutineScope.launch { threadVm.continueInterruptedThread() } },
                    onRestartClick = { coroutineScope.launch { threadVm.restartInterruptedThread() } },
                    onResolveSideEffect = { id, act ->
                        coroutineScope.launch { threadVm.resolveSideEffect(id, act) }
                    },
                    onBeginEditQueued = threadVm::beginEditQueuedMessage,
                    onEditingQueuedTextChange = threadVm::updateEditingQueuedText,
                    onSaveEditQueued = { coroutineScope.launch { threadVm.saveEditedQueuedMessage() } },
                    onCancelEditQueued = threadVm::cancelEditQueuedMessage,
                    onWithdrawQueued = { id -> coroutineScope.launch { threadVm.withdrawQueuedMessage(id) } },
                    onToggleReaction = { msgId, emoji ->
                        coroutineScope.launch { threadVm.toggleReaction(msgId, emoji) }
                    },
                    onPinDecision = { msgId, what, why ->
                        coroutineScope.launch { threadVm.pinDecision(msgId, what, why) }
                    },
                    onEditCatchUp = { txt -> coroutineScope.launch { threadVm.editCatchUpCard(txt) } },
                    onAnswerQuestion = { ans -> coroutineScope.launch { threadVm.answerQuestion(ans) } },
                    onSignOffRelease = { reqId, dec ->
                        coroutineScope.launch { threadVm.signOffRelease(reqId, dec) }
                    },
                    onCancelJob = { jid -> coroutineScope.launch { threadVm.cancelJob(jid) } },
                    onRetryJob = { jid -> coroutineScope.launch { threadVm.retryJob(jid) } },
                    onBack = onClearRoute,
                    zoneId = zoneId,
                )
            }

            is GuildDeepLinkRoute.NewThread -> {
                val newThreadVm = remember(route.projectId, newThreadGateway) {
                    NewThreadViewModel(
                        projects = model.projects,
                        preselectedProjectId = route.projectId,
                        currentMemberId = model.meState.member?.id.orEmpty(),
                        gateway = newThreadGateway,
                        onThreadCreated = onThreadCreated,
                    )
                }
                LaunchedEffect(model.projects, route.projectId) {
                    newThreadVm.updateProjects(model.projects, route.projectId)
                }
                val ntState by newThreadVm.uiState.collectAsState()
                NewThreadScreen(
                    state = ntState,
                    onSelectProject = newThreadVm::selectProject,
                    onSelectVisibility = newThreadVm::selectVisibility,
                    onSelectBackend = newThreadVm::selectBackend,
                    onTitleChange = newThreadVm::updateTitle,
                    onPromptChange = newThreadVm::updateInitialPrompt,
                    onBudgetChange = newThreadVm::updateBudgetDollarsText,
                    onCreateClick = { coroutineScope.launch { newThreadVm.createThread() } },
                    onBack = onClearRoute,
                )
            }

            is GuildDeepLinkRoute.Project -> {
                val overviewVm = remember(route.id, projectOverviewGateway) {
                    ProjectOverviewViewModel(
                        projectId = route.id,
                        gateway = projectOverviewGateway,
                    )
                }
                LaunchedEffect(route.id, projectOverviewGateway) {
                    overviewVm.refreshFromHub()
                }
                val project = model.projects.firstOrNull { it.id == route.id }
                val combinedThreads = remember(model.threads, model.meState.myThreads) {
                    (model.threads + model.meState.myThreads).distinctBy { it.id }
                }
                val combinedJobs = remember(model.jobs, model.buildqState.jobs) {
                    (model.jobs + model.buildqState.jobs).distinctBy { it.id }
                }
                overviewVm.updateSources(
                    project = project,
                    member = model.meState.member,
                    threads = combinedThreads,
                    jobs = combinedJobs,
                    locks = model.projectLocks[route.id].orEmpty(),
                    pullRequests = model.projectPrs[route.id].orEmpty(),
                    sideEffects = model.sideEffects,
                    hubStatus = model.hubStatus.status,
                    queueManualWindow = model.buildqState.status?.manualWindow,
                    nowMs = model.nowMs,
                )
                val ovState by overviewVm.uiState.collectAsState()
                Column(modifier = Modifier.fillMaxSize()) {
                    TextButton(
                        onClick = onClearRoute,
                        modifier = Modifier
                            .padding(horizontal = GuildSpacing.S3, vertical = GuildSpacing.S1)
                            .heightIn(min = 48.dp),
                    ) {
                        Text(guildString(L10nR.string.common__back), style = GuildTheme.typography.label)
                    }
                    ProjectOverviewScreen(
                        state = ovState,
                        onSelectFilter = overviewVm::setThreadFilter,
                        onNavigateRoute = onNavigateRoute,
                        onCancelJob = onCancelJob,
                        zoneId = zoneId,
                        modifier = Modifier.weight(1f),
                    )
                }
            }

            else -> {
                GenericDetailRouteContent(
                    model = model,
                    onClearRoute = onClearRoute,
                    onNavigateRoute = onNavigateRoute,
                    onOpenSetupReadOnly = onOpenSetupReadOnly,
                    onToggleLocale = onToggleLocale,
                    onSelectTheme = onSelectTheme,
                    onToggleCrashReporting = onToggleCrashReporting,
                    emergencyAuthenticator = emergencyAuthenticator,
                    emergencyAdminGateway = emergencyAdminGateway,
                    onCancelJob = onCancelJob,
                    zoneId = zoneId,
                )
            }
        }
    }
}

@Composable
private fun GenericDetailRouteContent(
    model: ShellUiModel,
    onClearRoute: () -> Unit,
    onNavigateRoute: (GuildDeepLinkRoute) -> Unit,
    onOpenSetupReadOnly: () -> Unit,
    onToggleLocale: (GuildLocale) -> Unit,
    onSelectTheme: (GuildThemePreference) -> Unit,
    onToggleCrashReporting: (Boolean) -> Unit,
    emergencyAuthenticator: EmergencyBiometricAuthenticator?,
    emergencyAdminGateway: EmergencyAdminGateway?,
    onCancelJob: (String) -> Unit,
    zoneId: ZoneId,
) {
    val backAction: (() -> Unit)? = if (isDeepLinkDetailRoute(model.activeRoute)) onClearRoute else null

    when (val route = model.activeRoute) {
        is GuildDeepLinkRoute.Run -> {
            val detail = model.runDetails[route.id] ?: RunDetailUiState(
                run = RunSummaryUiItem(id = route.id),
                jobs = model.jobs.filter { it.id == route.id || it.turnId == route.id },
                jobLogTails = model.jobLogTails,
                currentMemberId = model.meState.member?.id.orEmpty(),
                window = model.hubStatus.status?.window,
                queueManualWindow = model.buildqState.status?.manualWindow,
                nowMs = model.nowMs,
            )
            RunDetailScreen(
                state = detail,
                onOpenJobWorkspace = { jobId -> onNavigateRoute(GuildDeepLinkRoute.Job(jobId)) },
                onCancelJob = onCancelJob,
                onBack = backAction,
                zoneId = zoneId,
            )
        }

        GuildDeepLinkRoute.RunsHistory -> {
            RunsTabScreen(
                model = model,
                onNavigateRoute = onNavigateRoute,
                onCancelJob = onCancelJob,
                zoneId = zoneId,
            )
        }

        is GuildDeepLinkRoute.Job -> {
            val wsState = model.buildWorkspaces[route.id] ?: BuildWorkspaceUiState(
                jobId = route.id,
                buildLogText = model.jobLogTails[route.id].orEmpty(),
                queueJobs = model.jobs,
                hubStatus = model.hubStatus.status,
                queueManualWindow = model.buildqState.status?.manualWindow,
                currentMemberId = model.meState.member?.id.orEmpty(),
                nowMs = model.nowMs,
            )
            BuildWorkspaceScreen(
                state = wsState,
                onCancelJob = onCancelJob,
                onOpenRunDetail = { runId -> onNavigateRoute(GuildDeepLinkRoute.Run(runId)) },
                onBack = backAction,
                zoneId = zoneId,
            )
        }

        is GuildDeepLinkRoute.Search -> {
            SearchScreen(
                state = model.searchState.copy(
                    initialQuery = route.query ?: model.searchState.initialQuery,
                    currentMemberId = model.meState.member?.id.orEmpty(),
                ),
                onNavigateRoute = onNavigateRoute,
                onBack = backAction,
            )
        }

        GuildDeepLinkRoute.Notifications -> {
            NotificationsScreen(
                state = model.notificationsState.copy(
                    focusUntilMs = model.notificationsState.focusUntilMs ?: model.meState.member?.focusUntil,
                    notifications = if (model.notificationsState.notifications.isNotEmpty()) {
                        model.notificationsState.notifications
                    } else {
                        model.meState.notifications
                    },
                    nowMs = model.nowMs,
                ),
                onNavigateRoute = onNavigateRoute,
                onBack = backAction,
                zoneId = zoneId,
            )
        }

        is GuildDeepLinkRoute.ProjectBoard -> {
            val project = model.projects.firstOrNull { it.id == route.projectId }
            ProjectBoardScreen(
                state = ProjectBoardUiState(
                    projectId = route.projectId,
                    projectName = project?.name.orEmpty(),
                    cards = model.boardCardsByProject[route.projectId].orEmpty(),
                ),
                onOpenBacklogItem = { id -> onNavigateRoute(GuildDeepLinkRoute.BacklogItem(id)) },
                onBack = backAction,
            )
        }

        is GuildDeepLinkRoute.BacklogItem -> {
            val itemState = model.backlogItems[route.id] ?: BacklogItemUiState(
                item = BacklogItemRecord(id = route.id, key = route.id, title = route.id),
            )
            BacklogItemScreen(
                state = itemState,
                onOpenThread = { tid -> onNavigateRoute(GuildDeepLinkRoute.Thread(tid)) },
                onStartThreadFromItem = { pid -> onNavigateRoute(GuildDeepLinkRoute.NewThread(pid)) },
                onBack = backAction,
            )
        }

        GuildDeepLinkRoute.TeamDashboard -> {
            TeamDashboardTodayScreen(
                state = model.teamDashboardState.copy(nowMs = model.nowMs),
                onOpenMemberDrilldown = { mid -> onNavigateRoute(GuildDeepLinkRoute.TeamDrilldown(personId = mid)) },
                onOpenProjectDrilldown = { pid -> onNavigateRoute(GuildDeepLinkRoute.TeamDrilldown(projectId = pid)) },
                onBack = backAction,
                zoneId = zoneId,
            )
        }

        is GuildDeepLinkRoute.TeamDrilldown -> {
            val ddState = model.teamDrilldownState ?: TeamDrilldownUiState(
                subjectTitle = route.personId ?: route.projectId ?: guildString(L10nR.string.page__p15__title),
                activeTimeEnabled = model.teamDashboardState.activeTimeEnabled,
                nowMs = model.nowMs,
            )
            TeamDrilldownScreen(
                state = ddState,
                onOpenThread = { tid -> onNavigateRoute(GuildDeepLinkRoute.Thread(tid)) },
                onBack = backAction,
                zoneId = zoneId,
            )
        }

        GuildDeepLinkRoute.Settings,
        GuildDeepLinkRoute.SettingsPrivacy,
        GuildDeepLinkRoute.Privacy -> {
            val settingsUi = (model.settingsState ?: SettingsUiState()).copy(
                member = model.settingsState?.member ?: model.meState.member,
                themePreference = model.themePreference,
                crashPolicy = model.crashPolicy,
            )
            SettingsScreen(
                state = settingsUi,
                onSelectTheme = onSelectTheme,
                onToggleLocale = onToggleLocale,
                onToggleCrashReporting = onToggleCrashReporting,
                onOpenSigningOverview = { onNavigateRoute(GuildDeepLinkRoute.AdminPeople(tab = "signing")) },
                onBack = backAction,
            )
        }

        GuildDeepLinkRoute.SettingsSigning -> {
            AdminPeopleScreen(
                state = model.adminPeopleState.copy(initialTab = AdminPeopleTab.SIGNING),
                onBack = backAction,
            )
        }

        is GuildDeepLinkRoute.AdminHub -> {
            val hubUi = (model.adminHubState ?: AdminHubUiState(
                hubStatus = model.hubStatus.status ?: HubStatusState(),
                currentMember = model.meState.member,
            )).copy(
                initialTab = AdminHubTab.fromSlug(route.tab),
                isOnline = model.isHubOnline,
            )
            AdminHubScreen(
                state = hubUi,
                authenticator = emergencyAuthenticator ?: remember { DeterministicEmergencyBiometricAuthenticator() },
                gateway = emergencyAdminGateway ?: NoOpEmergencyAdminGateway,
                onBack = backAction,
                zoneId = zoneId,
            )
        }

        is GuildDeepLinkRoute.Alert -> {
            val hubUi = (model.adminHubState ?: AdminHubUiState(
                hubStatus = model.hubStatus.status ?: HubStatusState(),
                currentMember = model.meState.member,
            )).copy(
                initialTab = AdminHubTab.HEALTH,
                isOnline = model.isHubOnline,
                highlightAlertId = route.id,
            )
            AdminHubScreen(
                state = hubUi,
                authenticator = emergencyAuthenticator ?: remember { DeterministicEmergencyBiometricAuthenticator() },
                gateway = emergencyAdminGateway ?: NoOpEmergencyAdminGateway,
                onBack = backAction,
                zoneId = zoneId,
            )
        }

        is GuildDeepLinkRoute.AdminPeople -> {
            AdminPeopleScreen(
                state = model.adminPeopleState.copy(initialTab = AdminPeopleTab.fromSlug(route.tab)),
                onBack = backAction,
            )
        }

        GuildDeepLinkRoute.AdminAudit -> {
            AdminAuditScreen(
                state = model.adminAuditState,
                onBack = backAction,
            )
        }

        is GuildDeepLinkRoute.Brief -> {
            MorningBriefScreen(
                state = model.morningBriefState.copy(
                    date = route.date ?: model.morningBriefState.date,
                ),
                onOpenRun = { rid -> onNavigateRoute(GuildDeepLinkRoute.Run(rid)) },
                onBack = backAction,
            )
        }

        GuildDeepLinkRoute.UsageLedger -> {
            UsageLedgerScreen(
                state = model.usageLedgerState,
                onBack = backAction,
            )
        }

        is GuildDeepLinkRoute.DailyLog -> {
            DailyLogAndUpdatesScreen(
                state = model.dailyLogState.copy(
                    date = route.date ?: model.dailyLogState.date,
                ),
                onBack = backAction,
            )
        }

        is GuildDeepLinkRoute.Automations -> {
            AutomationsScreen(
                state = model.automationsState,
                onOpenAutomation = { id -> onNavigateRoute(GuildDeepLinkRoute.AutomationBuilder(id)) },
                onBack = backAction,
            )
        }

        is GuildDeepLinkRoute.AutomationBuilder -> {
            val builderState = model.automationBuilders[route.id] ?: AutomationBuilderUiState(
                automation = model.automationsState.automations.firstOrNull { it.id == route.id }
                    ?: AutomationUiItem(
                        id = route.id,
                        name = route.id,
                        ownerName = "",
                        state = "active",
                        triggerSummary = "",
                    ),
            )
            AutomationBuilderReadOnlyScreen(
                state = builderState,
                onBack = backAction,
            )
        }

        is GuildDeepLinkRoute.Library -> {
            LibraryScreen(
                state = model.libraryState,
                onBack = backAction,
            )
        }

        is GuildDeepLinkRoute.StageArchive -> {
            val archiveState = route.projectId?.let { model.stageArchivesByProject[it] }
                ?: model.stageArchivesByProject.values.firstOrNull()
                ?: StageArchiveUiState()
            StageArchiveScreen(
                state = archiveState,
                onBack = backAction,
            )
        }

        GuildDeepLinkRoute.Setup -> {
            Column(
                modifier = Modifier
                    .fillMaxSize()
                    .padding(GuildSpacing.S4),
            ) {
                OutlinedButton(
                    onClick = onOpenSetupReadOnly,
                    shape = GuildRadii.ButtonShape,
                ) {
                    Text(text = guildString(R.string.setup_view_progress))
                }
            }
        }

        else -> {
            GuildEmptyState(
                message = guildString(R.string.detail_select_item),
                icon = GuildIcon.GUILD_MARK,
            )
        }
    }
}

private object NoOpEmergencyAdminGateway : EmergencyAdminGateway {
    override suspend fun ackAlert(alertId: String, confirm: EmergencyConfirm) = Unit
    override suspend fun assignAlert(alertId: String, toMemberId: String, confirm: EmergencyConfirm) = Unit
    override suspend fun pauseQueue(confirm: EmergencyConfirm) = Unit
    override suspend fun resumeQueue(confirm: EmergencyConfirm) = Unit
    override suspend fun runHeavyJobsNow(confirm: EmergencyConfirm) = Unit
    override suspend fun drainOrEnableNode(nodeId: String, enable: Boolean, confirm: EmergencyConfirm) = Unit
    override suspend fun killSwitch(on: Boolean, scope: String, confirm: EmergencyConfirm) = Unit
}

@Composable
private fun tabLabel(tab: GuildTab): String = when (tab) {
    GuildTab.HOME -> guildString(L10nR.string.page__p02__title)
    GuildTab.PROJECTS -> guildString(L10nR.string.page__p03__title)
    GuildTab.INBOX -> guildString(L10nR.string.page__p09__title)
    GuildTab.RUNS -> guildString(R.string.tab_runs)
    GuildTab.ME -> guildString(R.string.tab_me)
}

@Composable
private fun routeOrTabTitle(route: GuildDeepLinkRoute, tab: GuildTab): String = when (route) {
    is GuildDeepLinkRoute.Thread -> guildString(L10nR.string.page__p05__title)
    is GuildDeepLinkRoute.NewThread -> guildString(L10nR.string.page__p06__title)
    is GuildDeepLinkRoute.Project -> guildString(L10nR.string.page__p04__title)
    is GuildDeepLinkRoute.ProjectBoard -> guildString(L10nR.string.page__p22__title)
    is GuildDeepLinkRoute.BacklogItem -> guildString(L10nR.string.page__p29__title)
    is GuildDeepLinkRoute.Run -> guildString(L10nR.string.page__p07__title)
    GuildDeepLinkRoute.RunsHistory -> guildString(L10nR.string.page__p12__title)
    is GuildDeepLinkRoute.Job -> guildString(L10nR.string.page__p08__title)
    is GuildDeepLinkRoute.Search -> guildString(L10nR.string.page__p16__title)
    GuildDeepLinkRoute.Notifications -> guildString(L10nR.string.page__p30__title)
    GuildDeepLinkRoute.TeamDashboard -> guildString(L10nR.string.page__p14__title)
    is GuildDeepLinkRoute.TeamDrilldown -> guildString(L10nR.string.page__p15__title)
    is GuildDeepLinkRoute.Brief -> guildString(L10nR.string.page__p23__title)
    GuildDeepLinkRoute.UsageLedger -> guildString(L10nR.string.page__p24__title)
    is GuildDeepLinkRoute.DailyLog -> guildString(L10nR.string.page__p25__title)
    is GuildDeepLinkRoute.Alert -> guildString(L10nR.string.page__p18__title)
    is GuildDeepLinkRoute.AdminHub -> guildString(L10nR.string.page__p18__title)
    is GuildDeepLinkRoute.AdminPeople -> guildString(L10nR.string.page__p19__title)
    GuildDeepLinkRoute.AdminAudit -> guildString(L10nR.string.page__p20__title)
    GuildDeepLinkRoute.Settings -> guildString(L10nR.string.page__p17__title)
    GuildDeepLinkRoute.SettingsPrivacy, GuildDeepLinkRoute.Privacy -> guildString(L10nR.string.settings__privacy__title)
    GuildDeepLinkRoute.SettingsSigning -> guildString(L10nR.string.settings__signing__card_title)
    is GuildDeepLinkRoute.Automations -> guildString(L10nR.string.page__p10__title)
    is GuildDeepLinkRoute.AutomationBuilder -> guildString(L10nR.string.page__p11__title)
    is GuildDeepLinkRoute.Library -> guildString(L10nR.string.page__p13__title)
    is GuildDeepLinkRoute.StageArchive -> guildString(L10nR.string.page__p26__title)
    GuildDeepLinkRoute.Setup -> guildString(L10nR.string.page__p28__title)
    else -> tabLabel(tab)
}

private fun isDeepLinkDetailRoute(route: GuildDeepLinkRoute): Boolean = when (route) {
    GuildDeepLinkRoute.Home,
    GuildDeepLinkRoute.Inbox,
    is GuildDeepLinkRoute.AuthCallback -> false
    else -> true
}

val EXPANDED_BREAKPOINT_DP: Dp = 840.dp
