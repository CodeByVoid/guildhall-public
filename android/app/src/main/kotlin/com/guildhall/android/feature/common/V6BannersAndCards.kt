package com.guildhall.android.feature.common

import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import com.guildhall.android.R
import com.guildhall.core.designsystem.GuildBadgeTone
import com.guildhall.core.designsystem.GuildCard
import com.guildhall.core.designsystem.GuildIcon
import com.guildhall.core.designsystem.GuildIconImage
import com.guildhall.core.designsystem.GuildRadii
import com.guildhall.core.designsystem.GuildSpacing
import com.guildhall.core.designsystem.GuildStatusPill
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.designsystem.GuildToneColors
import com.guildhall.core.designsystem.resolveColors
import com.guildhall.core.l10n.LocalGuildLocale
import com.guildhall.core.l10n.guildString
import com.guildhall.core.model.BuildJobRecord
import com.guildhall.core.model.ManualWindowState
import com.guildhall.core.model.WindowStatusState
import com.guildhall.v1.JobState
import com.guildhall.v1.RouteKind
import java.time.ZoneId
import com.guildhall.core.l10n.R as L10nR

const val TEST_TAG_WINDOW_BANNER = "v6_window_banner"
const val TEST_TAG_MEMORY_PRESSURE_BANNER = "v6_memory_pressure_banner"
const val TEST_TAG_JOB_CARD_PREFIX = "v6_job_card_"

/**
 * V6 Exclusive Window Banner driven strictly by `{start}`, `{end}`, and live `{countdown}`
 * (Dev Plan §4.9, §19.19, WP-204/WP-211; R13, R37, R48) with zero hardcoded window hours.
 */
@Composable
fun ExclusiveWindowBannerCard(
    banner: WindowBannerModel,
    modifier: Modifier = Modifier,
) {
    val palette = banner.tone.resolveColors()
    val colors = GuildTheme.colors
    val headline = when (banner.phase) {
        WindowBannerPhase.DURING_SCHEDULED -> guildString(
            L10nR.string.hub__window__banner__during,
            banner.endText,
            banner.countdownText,
        )
        WindowBannerPhase.DURING_MANUAL -> {
            val attr = banner.manualAttribution
            if (attr != null && banner.endText.isNotBlank()) {
                guildString(L10nR.string.window__banner__manual, attr.actorName, attr.startedAtClock, banner.endText)
            } else {
                guildString(L10nR.string.hub__window__banner__during, banner.endText, banner.countdownText)
            }
        }
        WindowBannerPhase.BEFORE_TURNS -> guildString(
            L10nR.string.window__banner__before_turns,
            banner.startText,
            banner.endText,
            banner.countdownText,
        )
        WindowBannerPhase.BEFORE_JOBS -> guildString(
            L10nR.string.window__banner__before_jobs,
            banner.startText,
            banner.countdownText,
        )
    }

    Surface(
        modifier = modifier
            .testTag(TEST_TAG_WINDOW_BANNER)
            .semantics(mergeDescendants = true) {}
            .fillMaxWidth(),
        shape = GuildRadii.CardShape,
        color = palette.background,
        border = BorderStroke(1.dp, palette.border),
    ) {
        Column(
            modifier = Modifier
                .fillMaxWidth()
                .padding(GuildSpacing.S3),
            verticalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
        ) {
            Row(
                verticalAlignment = Alignment.Top,
                horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
            ) {
                GuildIconImage(
                    icon = GuildIcon.EXCLUSIVE_WINDOW,
                    contentDescription = null,
                    modifier = Modifier.size(GuildSpacing.S5),
                    tint = palette.foreground,
                )
                Column(
                    modifier = Modifier.weight(1f),
                    verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
                ) {
                    Text(
                        text = headline,
                        style = GuildTheme.typography.headline,
                        color = colors.textPrimary,
                    )
                    if (banner.manualAttribution != null) {
                        Text(
                            text = formatManualAttributionLine(banner.manualAttribution),
                            style = GuildTheme.typography.bodyCompact,
                            color = palette.foreground,
                        )
                    }
                }
            }
            Row(
                horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                if (banner.startText.isNotBlank() && banner.endText.isNotBlank()) {
                    GuildStatusPill(
                        label = guildString(R.string.home_window_range, banner.startText, banner.endText),
                        tone = banner.tone,
                        icon = GuildIcon.EXCLUSIVE_WINDOW,
                    )
                }
                if (banner.countdownText.isNotBlank()) {
                    GuildStatusPill(
                        label = guildString(L10nR.string.hub__status__window__countdown, banner.countdownText),
                        tone = GuildBadgeTone.NEUTRAL,
                        icon = GuildIcon.CLOCK_ETA,
                    )
                }
            }
        }
    }
}

/**
 * V6 Memory-Pressure Banner rendering "Hub is short of memory", "usually under 2 minutes",
 * and "your turn starts automatically" in both `en` and `zh-Hans` (Dev Plan §19.19, R48).
 */
@Composable
fun MemoryPressureBannerCard(
    model: MemoryPressureModel,
    modifier: Modifier = Modifier,
) {
    val tone = if (model.isCritical) GuildBadgeTone.CRITICAL else GuildBadgeTone.WARNING
    val palette = tone.resolveColors()
    val colors = GuildTheme.colors

    Surface(
        modifier = modifier
            .testTag(TEST_TAG_MEMORY_PRESSURE_BANNER)
            .semantics(mergeDescendants = true) {}
            .fillMaxWidth(),
        shape = GuildRadii.CardShape,
        color = palette.background,
        border = BorderStroke(1.dp, palette.border),
    ) {
        Row(
            modifier = Modifier
                .fillMaxWidth()
                .padding(GuildSpacing.S3),
            horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
            verticalAlignment = Alignment.Top,
        ) {
            GuildIconImage(
                icon = if (model.isCritical) GuildIcon.ALERT_CRITICAL else GuildIcon.ALERT_WARNING,
                contentDescription = null,
                modifier = Modifier.size(GuildSpacing.S5),
                tint = palette.foreground,
            )
            Column(
                modifier = Modifier.weight(1f),
                verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
            ) {
                Text(
                    text = guildString(L10nR.string.hub__status__memory_pressure),
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
                Text(
                    text = guildString(L10nR.string.hub__status__memory__next),
                    style = GuildTheme.typography.bodyCompact,
                    color = colors.textSecondary,
                )
            }
        }
    }
}

/**
 * Reusable V6 Build Job Card rendered in P02 Home "My jobs", P04 Project overview recent builds,
 * and P05 Thread inline build cards (Dev Plan §4.7, §19.19, WP-204/WP-211).
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
fun BuildJobStatusCard(
    job: BuildJobRecord,
    projectName: String? = null,
    window: WindowStatusState? = null,
    queueManualWindow: ManualWindowState? = null,
    nowMs: Long,
    zoneId: ZoneId = ZoneId.systemDefault(),
    logTailText: String? = null,
    canCancel: Boolean = false,
    onCancel: (() -> Unit)? = null,
    onRetry: (() -> Unit)? = null,
    onClick: (() -> Unit)? = null,
    modifier: Modifier = Modifier,
) {
    val locale = LocalGuildLocale.current
    val colors = GuildTheme.colors
    val (stateTone, stateIcon) = V6BuildQueuePresentation.jobStateToneAndIcon(job.state)
    val stateLabel = jobStateLabel(job.state)
    val route = V6BuildQueuePresentation.resolveRoute(job, window, locale, zoneId)
    val routeLabel = routeLabelString(route)
    val eta = V6BuildQueuePresentation.resolveEta(job, locale, nowMs, zoneId)
    val manualAttr = if (V6BuildQueuePresentation.isHeavyJob(job) || job.manualWindow != null || window?.manual == true) {
        V6BuildQueuePresentation.resolveManualWindowAttribution(
            jobManual = job.manualWindow,
            queueManual = queueManualWindow,
            window = window,
            locale = locale,
            zoneId = zoneId,
        )
    } else {
        null
    }

    var logExpanded by rememberSaveable(job.id) { mutableStateOf(false) }

    val cardModifier = modifier
        .testTag("$TEST_TAG_JOB_CARD_PREFIX${job.id}")
        .fillMaxWidth()
        .let { if (onClick != null) it.clickable(onClick = onClick) else it }

    GuildCard(modifier = cardModifier) {
        Row(
            modifier = Modifier.fillMaxWidth(),
            horizontalArrangement = Arrangement.SpaceBetween,
            verticalAlignment = Alignment.CenterVertically,
        ) {
            Column(
                modifier = Modifier.weight(1f),
                verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
            ) {
                val title = job.title.ifBlank {
                    val kindText = V6BuildQueuePresentation.jobKindDisplay(job.kind)
                    if (!projectName.isNullOrBlank()) "$kindText · $projectName" else kindText
                }
                Text(
                    text = title,
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                    maxLines = 2,
                    overflow = TextOverflow.Ellipsis,
                )
                if (!projectName.isNullOrBlank() && job.title.isNotBlank()) {
                    Text(
                        text = projectName,
                        style = GuildTheme.typography.caption,
                        color = colors.textSecondary,
                        maxLines = 1,
                        overflow = TextOverflow.Ellipsis,
                    )
                }
            }
            Spacer(modifier = Modifier.size(GuildSpacing.S2))
            GuildStatusPill(
                label = stateLabel,
                tone = stateTone,
                icon = stateIcon,
            )
        }

        Spacer(modifier = Modifier.height(GuildSpacing.S2))

        FlowRow(
            horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
            verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
        ) {
            GuildStatusPill(
                label = routeLabel,
                tone = route.tone,
                icon = route.icon,
            )
            if (eta?.position != null) {
                GuildStatusPill(
                    label = guildString(R.string.home_position_badge, eta.position),
                    tone = GuildBadgeTone.INFO,
                    icon = GuildIcon.BUILD_QUEUE,
                )
            }
            if (job.nodeRequired) {
                GuildStatusPill(
                    label = guildString(L10nR.string.job__node_required__chip),
                    tone = GuildBadgeTone.WARNING,
                    icon = GuildIcon.BUILD_NODE,
                )
            }
        }

        // Queue position + nullable ETA (omitted cleanly when < 3 samples / etaAt == null).
        if (eta != null) {
            Spacer(modifier = Modifier.height(GuildSpacing.S2))
            val etaLine = when {
                eta.position != null && eta.formattedEtaClock != null ->
                    guildString(L10nR.string.queue__eta__position, eta.position.toString(), eta.formattedEtaClock)
                eta.formattedEtaClock != null ->
                    guildString(L10nR.string.queue__eta, eta.formattedEtaClock)
                eta.position != null ->
                    guildString(L10nR.string.queue__eta__no_estimate, eta.position.toString())
                else -> ""
            }
            if (etaLine.isNotEmpty()) {
                Text(
                    text = etaLine,
                    style = GuildTheme.typography.bodyCompact,
                    color = colors.textSecondary,
                )
            }
        }

        // Dynamic heavy-window wait reason (zero literal clock times).
        if (route.isHeavyWindowWait) {
            Spacer(modifier = Modifier.height(GuildSpacing.S1))
            val waitText = if (!route.windowWaitStart.isNullOrBlank()) {
                guildString(L10nR.string.job__wait__heavy_window, route.windowWaitStart)
            } else {
                guildString(L10nR.string.job__wait__heavy_manual)
            }
            Text(
                text = waitText,
                style = GuildTheme.typography.caption,
                color = colors.statusWarning,
            )
        }

        // Manual "Run heavy jobs now" attribution.
        if (manualAttr != null) {
            Spacer(modifier = Modifier.height(GuildSpacing.S1))
            Text(
                text = formatManualAttributionLine(manualAttr),
                style = GuildTheme.typography.caption,
                color = colors.statusInfo,
            )
        }

        if (job.summary.isNotBlank()) {
            Spacer(modifier = Modifier.height(GuildSpacing.S1))
            Text(
                text = job.summary,
                style = GuildTheme.typography.caption,
                color = colors.textSecondary,
                maxLines = 3,
                overflow = TextOverflow.Ellipsis,
            )
        }

        val hasLog = !logTailText.isNullOrBlank()
        val showCancel = canCancel && onCancel != null && V6BuildQueuePresentation.isActiveJobState(job.state)
        val showRetry = onRetry != null && (
            job.state == JobState.JOB_STATE_FAILED.name ||
                job.state == JobState.JOB_STATE_CANCELLED.name ||
                job.state == JobState.JOB_STATE_TIMED_OUT.name ||
                job.state == JobState.JOB_STATE_INTERRUPTED.name
            )

        if (hasLog || showCancel || showRetry) {
            Spacer(modifier = Modifier.height(GuildSpacing.S2))
            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                if (hasLog) {
                    TextButton(
                        onClick = { logExpanded = !logExpanded },
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(
                            text = if (logExpanded) {
                                guildString(R.string.thread_tool_collapse_log)
                            } else {
                                guildString(R.string.thread_tool_expand_log)
                            },
                            style = GuildTheme.typography.label,
                        )
                    }
                }
                if (showCancel) {
                    OutlinedButton(
                        onClick = onCancel,
                        shape = GuildRadii.ButtonShape,
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(
                            text = guildString(R.string.thread_build_cancel),
                            style = GuildTheme.typography.label,
                            color = colors.statusCritical,
                        )
                    }
                }
                if (showRetry) {
                    OutlinedButton(
                        onClick = onRetry,
                        shape = GuildRadii.ButtonShape,
                        modifier = Modifier.heightIn(min = 48.dp),
                    ) {
                        Text(
                            text = guildString(R.string.thread_build_retry),
                            style = GuildTheme.typography.label,
                        )
                    }
                }
            }
        }

        if (hasLog && logExpanded) {
            Spacer(modifier = Modifier.height(GuildSpacing.S2))
            PrecomputedLogView(
                logId = "job_${job.id}",
                logText = logTailText.orEmpty(),
            )
        }
    }
}

@Composable
fun RoleBadgePill(
    roleSlug: String,
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors
    val palette: GuildToneColors = when (roleSlug) {
        "owner", "super_admin" -> GuildToneColors(
            colors.chipRoleSuperAdminText,
            colors.chipRoleSuperAdminBg,
            colors.chipRoleSuperAdminBorder,
        )
        "admin" -> GuildToneColors(colors.chipRoleAdminText, colors.chipRoleAdminBg, colors.chipRoleAdminBorder)
        "lead", "dept_lead" -> GuildToneColors(colors.chipRoleLeadText, colors.chipRoleLeadBg, colors.chipRoleLeadBorder)
        "release_manager" -> GuildToneColors(
            colors.chipRoleReleaseManagerText,
            colors.chipRoleReleaseManagerBg,
            colors.chipRoleReleaseManagerBorder,
        )
        "executive" -> GuildToneColors(
            colors.chipRoleExecutiveText,
            colors.chipRoleExecutiveBg,
            colors.chipRoleExecutiveBorder,
        )
        "developer" -> GuildToneColors(
            colors.chipRoleDeveloperText,
            colors.chipRoleDeveloperBg,
            colors.chipRoleDeveloperBorder,
        )
        "builder" -> GuildToneColors(
            colors.chipRoleBuilderText,
            colors.chipRoleBuilderBg,
            colors.chipRoleBuilderBorder,
        )
        else -> GuildToneColors(colors.chipNeutralText, colors.chipNeutralBg, colors.chipNeutralBorder)
    }

    val label = when (roleSlug) {
        "owner" -> guildString(L10nR.string.role__owner)
        "super_admin" -> guildString(L10nR.string.role__super_admin)
        "admin" -> guildString(L10nR.string.role__admin)
        "dept_lead" -> guildString(L10nR.string.role__dept_lead)
        "lead" -> guildString(L10nR.string.role__lead)
        "release_manager" -> guildString(L10nR.string.role__release_manager)
        "executive" -> guildString(L10nR.string.role__executive)
        "developer" -> guildString(L10nR.string.role__developer)
        "builder" -> guildString(L10nR.string.role__builder)
        else -> guildString(L10nR.string.role__member)
    }

    Row(
        modifier = modifier
            .clip(GuildRadii.TagShape)
            .background(palette.background)
            .border(BorderStroke(1.dp, palette.border), GuildRadii.TagShape)
            .padding(horizontal = GuildSpacing.S2, vertical = GuildSpacing.S1),
        verticalAlignment = Alignment.CenterVertically,
        horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
    ) {
        GuildIconImage(
            icon = GuildIcon.ROLES,
            contentDescription = null,
            modifier = Modifier.size(GuildSpacing.S4),
            tint = palette.foreground,
        )
        Text(
            text = label,
            style = GuildTheme.typography.label,
            color = palette.foreground,
            maxLines = 1,
            overflow = TextOverflow.Ellipsis,
        )
    }
}

@Composable
fun formatManualAttributionLine(attr: ManualWindowAttributionDisplay): String =
    if (!attr.endClock.isNullOrBlank() && attr.startedAtClock.isNotBlank()) {
        guildString(L10nR.string.window__manual__started_by, attr.actorName, attr.startedAtClock, attr.endClock)
    } else if (attr.startedAtClock.isNotBlank()) {
        guildString(L10nR.string.hub__status__window__started_by, attr.actorName, attr.startedAtClock)
    } else {
        guildString(L10nR.string.hub__status__window__started_by, attr.actorName, "—")
    }

@Composable
fun routeLabelString(route: JobRouteDisplay): String = when (route.kind) {
    RouteKind.ROUTE_KIND_NODE.name -> guildString(L10nR.string.route__node, route.arg)
    RouteKind.ROUTE_KIND_CLOUD.name -> guildString(L10nR.string.route__cloud, route.arg)
    RouteKind.ROUTE_KIND_WINDOW.name -> guildString(L10nR.string.route__window)
    else -> guildString(L10nR.string.route__hub)
}

@Composable
fun jobStateLabel(state: String): String = when (state) {
    JobState.JOB_STATE_QUEUED.name -> guildString(R.string.home_job_state_queued)
    JobState.JOB_STATE_HELD.name -> guildString(R.string.home_job_state_held)
    JobState.JOB_STATE_PREPARING.name -> guildString(R.string.home_job_state_preparing)
    JobState.JOB_STATE_RUNNING.name -> guildString(R.string.home_job_state_running)
    JobState.JOB_STATE_SUCCEEDED.name -> guildString(R.string.home_job_state_succeeded)
    JobState.JOB_STATE_FAILED.name -> guildString(R.string.home_job_state_failed)
    JobState.JOB_STATE_CANCELLED.name -> guildString(R.string.home_job_state_cancelled)
    JobState.JOB_STATE_TIMED_OUT.name -> guildString(R.string.home_job_state_timed_out)
    JobState.JOB_STATE_INTERRUPTED.name -> guildString(R.string.home_job_state_interrupted)
    JobState.JOB_STATE_REPLACED.name -> guildString(R.string.home_job_state_replaced)
    else -> state.removePrefix("JOB_STATE_").lowercase()
}
