package com.guildhall.core.designsystem

import androidx.annotation.DrawableRes
import androidx.compose.foundation.isSystemInDarkTheme
import androidx.compose.material3.Icon
import androidx.compose.material3.LocalContentColor
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Shapes
import androidx.compose.material3.Typography
import androidx.compose.runtime.Composable
import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.runtime.ReadOnlyComposable
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.res.painterResource

/**
 * Material 3 theme backed exclusively by generated Guild Hall tokens (`Tokens.kt` / `Icons.kt`).
 * Spec: Dev Plan §10.2, §10.3, §14.2; Master Plan 15.1, C31.
 */
@Composable
fun GuildTheme(
    darkTheme: Boolean = isSystemInDarkTheme(),
    isExpandedWidth: Boolean = false,
    content: @Composable () -> Unit,
) {
    val guildColors = if (darkTheme) GuildDarkColors else GuildLightColors
    val guildTypography = if (isExpandedWidth) GuildDesktopTypography else GuildMobileTypography
    val materialColorScheme = if (darkTheme) {
        guildDarkMaterialColorScheme(guildColors)
    } else {
        guildLightMaterialColorScheme(guildColors)
    }
    val materialTypography = Typography(
        displaySmall = guildTypography.display,
        headlineMedium = guildTypography.titleLarge,
        headlineSmall = guildTypography.title,
        titleMedium = guildTypography.headline,
        bodyLarge = guildTypography.body,
        bodyMedium = guildTypography.bodyCompact,
        labelLarge = guildTypography.label,
        bodySmall = guildTypography.caption,
        labelSmall = guildTypography.micro,
    )
    val materialShapes = Shapes(
        extraSmall = GuildRadii.TagShape,
        small = GuildRadii.ButtonShape,
        medium = GuildRadii.CardShape,
        large = GuildRadii.ModalShape,
    )

    CompositionLocalProvider(
        LocalGuildColors provides guildColors,
        LocalGuildTypography provides guildTypography,
    ) {
        MaterialTheme(
            colorScheme = materialColorScheme,
            typography = materialTypography,
            shapes = materialShapes,
            content = content,
        )
    }
}

object GuildTheme {
    val colors: GuildColors
        @Composable
        @ReadOnlyComposable
        get() = LocalGuildColors.current

    val typography: GuildTypography
        @Composable
        @ReadOnlyComposable
        get() = LocalGuildTypography.current

    val spacing: GuildSpacing = GuildSpacing
    val radii: GuildRadii = GuildRadii
    val elevation: GuildElevation = GuildElevation
    val motion: GuildMotion = GuildMotion
}

/**
 * Resolves every generated `GuildIcon` enum constant to its generated vector drawable resource.
 */
@get:DrawableRes
val GuildIcon.drawableResId: Int
    get() = when (this) {
        GuildIcon.ADMIN -> R.drawable.ic_gh_admin
        GuildIcon.AI_SPARKLE -> R.drawable.ic_gh_ai_sparkle
        GuildIcon.ALERT_CRITICAL -> R.drawable.ic_gh_alert_critical
        GuildIcon.ALERT_INFO -> R.drawable.ic_gh_alert_info
        GuildIcon.ALERT_WARNING -> R.drawable.ic_gh_alert_warning
        GuildIcon.ARCHIVE -> R.drawable.ic_gh_archive
        GuildIcon.AUTOMATION -> R.drawable.ic_gh_automation
        GuildIcon.BACKUP -> R.drawable.ic_gh_backup
        GuildIcon.BELL -> R.drawable.ic_gh_bell
        GuildIcon.BOARD -> R.drawable.ic_gh_board
        GuildIcon.BRIEF -> R.drawable.ic_gh_brief
        GuildIcon.BUILD_NODE -> R.drawable.ic_gh_build_node
        GuildIcon.BUILD_QUEUE -> R.drawable.ic_gh_build_queue
        GuildIcon.CHECK_CIRCLE -> R.drawable.ic_gh_check_circle
        GuildIcon.CLOCK_ETA -> R.drawable.ic_gh_clock_eta
        GuildIcon.CLOUD_RUNNER -> R.drawable.ic_gh_cloud_runner
        GuildIcon.COMMENT -> R.drawable.ic_gh_comment
        GuildIcon.DIAGNOSTICS -> R.drawable.ic_gh_diagnostics
        GuildIcon.EXCLUSIVE_WINDOW -> R.drawable.ic_gh_exclusive_window
        GuildIcon.GUILD_MARK -> R.drawable.ic_gh_guild_mark
        GuildIcon.HANDOVER -> R.drawable.ic_gh_handover
        GuildIcon.HOME -> R.drawable.ic_gh_home
        GuildIcon.HUB_STATUS -> R.drawable.ic_gh_hub_status
        GuildIcon.INBOX -> R.drawable.ic_gh_inbox
        GuildIcon.KILL_SWITCH -> R.drawable.ic_gh_kill_switch
        GuildIcon.LEDGER -> R.drawable.ic_gh_ledger
        GuildIcon.LIBRARY -> R.drawable.ic_gh_library
        GuildIcon.LOCK -> R.drawable.ic_gh_lock
        GuildIcon.ON_DUTY -> R.drawable.ic_gh_on_duty
        GuildIcon.PRIVACY -> R.drawable.ic_gh_privacy
        GuildIcon.PROJECTS -> R.drawable.ic_gh_projects
        GuildIcon.ROLES -> R.drawable.ic_gh_roles
        GuildIcon.RUNS -> R.drawable.ic_gh_runs
        GuildIcon.SEARCH -> R.drawable.ic_gh_search
        GuildIcon.SETTINGS -> R.drawable.ic_gh_settings
        GuildIcon.SIGNING -> R.drawable.ic_gh_signing
        GuildIcon.TERMINAL -> R.drawable.ic_gh_terminal
        GuildIcon.THREAD -> R.drawable.ic_gh_thread
        GuildIcon.THREAD_STEER -> R.drawable.ic_gh_thread_steer
        GuildIcon.UPS_BATTERY -> R.drawable.ic_gh_ups_battery
        GuildIcon.WALL -> R.drawable.ic_gh_wall
    }

@Composable
fun GuildIconImage(
    icon: GuildIcon,
    contentDescription: String?,
    modifier: Modifier = Modifier,
    tint: Color = LocalContentColor.current,
) {
    Icon(
        painter = painterResource(id = icon.drawableResId),
        contentDescription = contentDescription,
        modifier = modifier,
        tint = tint,
    )
}
