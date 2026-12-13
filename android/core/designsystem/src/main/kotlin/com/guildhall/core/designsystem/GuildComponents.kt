package com.guildhall.core.designsystem

import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ColumnScope
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.material3.Button
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.Immutable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp

/**
 * Semantic badge/chip visual tones backed exclusively by generated `GuildColors` tokens.
 */
enum class GuildBadgeTone {
    NEUTRAL,
    INFO,
    SUCCESS,
    WARNING,
    CRITICAL,
    AI,
}

@Immutable
data class GuildToneColors(
    val foreground: Color,
    val background: Color,
    val border: Color,
)

@Composable
fun GuildBadgeTone.resolveColors(): GuildToneColors {
    val c = GuildTheme.colors
    return when (this) {
        GuildBadgeTone.NEUTRAL -> GuildToneColors(c.chipNeutralText, c.chipNeutralBg, c.chipNeutralBorder)
        GuildBadgeTone.INFO -> GuildToneColors(c.statusInfo, c.statusInfoTint, c.statusInfoBorder)
        GuildBadgeTone.SUCCESS -> GuildToneColors(c.statusSuccess, c.statusSuccessTint, c.statusSuccessBorder)
        GuildBadgeTone.WARNING -> GuildToneColors(c.statusWarning, c.statusWarningTint, c.statusWarningBorder)
        GuildBadgeTone.CRITICAL -> GuildToneColors(c.statusCritical, c.statusCriticalTint, c.statusCriticalBorder)
        GuildBadgeTone.AI -> GuildToneColors(c.accentAi, c.accentAiTint, c.accentAiBorder)
    }
}

/**
 * Compact semantic status pill using icon + text (never color alone, Dev Plan §7.13).
 */
@Composable
fun GuildStatusPill(
    label: String,
    tone: GuildBadgeTone = GuildBadgeTone.NEUTRAL,
    icon: GuildIcon? = null,
    modifier: Modifier = Modifier,
) {
    val palette = tone.resolveColors()
    Row(
        modifier = modifier
            .clip(GuildRadii.TagShape)
            .background(palette.background)
            .border(BorderStroke(1.dp, palette.border), GuildRadii.TagShape)
            .padding(horizontal = GuildSpacing.S2, vertical = GuildSpacing.S1),
        verticalAlignment = Alignment.CenterVertically,
        horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S1),
    ) {
        if (icon != null) {
            GuildIconImage(
                icon = icon,
                contentDescription = null,
                modifier = Modifier.size(GuildSpacing.S4),
                tint = palette.foreground,
            )
        }
        Text(
            text = label,
            style = GuildTheme.typography.label,
            color = palette.foreground,
            maxLines = 1,
            overflow = TextOverflow.Ellipsis,
        )
    }
}

/**
 * Neutral profile chip ("8 GB baseline" / "16 GB" / "24 GB+") using strictly neutral tokens
 * (never warning color, Master Plan V6-13, Dev Plan §14.2).
 */
@Composable
fun GuildProfileChip(
    label: String,
    modifier: Modifier = Modifier,
) {
    GuildStatusPill(
        label = label,
        tone = GuildBadgeTone.NEUTRAL,
        icon = GuildIcon.HUB_STATUS,
        modifier = modifier,
    )
}

/**
 * Token-styled surface card container.
 */
@Composable
fun GuildCard(
    modifier: Modifier = Modifier,
    elevated: Boolean = false,
    content: @Composable ColumnScope.() -> Unit,
) {
    val colors = GuildTheme.colors
    Surface(
        modifier = modifier,
        shape = GuildRadii.CardShape,
        color = if (elevated) colors.surfaceElevated else colors.surfacePrimary,
        border = BorderStroke(1.dp, colors.borderDefault),
        shadowElevation = if (elevated) GuildElevation.Sm else GuildElevation.None,
    ) {
        Column(
            modifier = Modifier
                .fillMaxWidth()
                .padding(GuildSpacing.S4),
            content = content,
        )
    }
}

/**
 * Desktop-only guidance notice banner ("Setup runs on a Mac or Windows computer" / "Continue on desktop").
 */
@Composable
fun DesktopOnlyBanner(
    title: String,
    subtitle: String? = null,
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors
    Surface(
        modifier = modifier.fillMaxWidth(),
        shape = GuildRadii.CardShape,
        color = colors.statusInfoTint,
        border = BorderStroke(1.dp, colors.statusInfoBorder),
    ) {
        Row(
            modifier = Modifier.padding(GuildSpacing.S4),
            horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
            verticalAlignment = Alignment.Top,
        ) {
            GuildIconImage(
                icon = GuildIcon.ALERT_INFO,
                contentDescription = null,
                modifier = Modifier.size(GuildSpacing.S5),
                tint = colors.statusInfo,
            )
            Column(verticalArrangement = Arrangement.spacedBy(GuildSpacing.S1)) {
                Text(
                    text = title,
                    style = GuildTheme.typography.headline,
                    color = colors.textPrimary,
                )
                if (!subtitle.isNullOrBlank()) {
                    Text(
                        text = subtitle,
                        style = GuildTheme.typography.bodyCompact,
                        color = colors.textSecondary,
                    )
                }
            }
        }
    }
}

@Composable
fun GuildEmptyState(
    message: String,
    icon: GuildIcon? = null,
    modifier: Modifier = Modifier,
) {
    Column(
        modifier = modifier
            .fillMaxWidth()
            .padding(GuildSpacing.S6),
        horizontalAlignment = Alignment.CenterHorizontally,
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        if (icon != null) {
            GuildIconImage(
                icon = icon,
                contentDescription = null,
                modifier = Modifier.size(GuildSpacing.S8),
                tint = GuildTheme.colors.textMuted,
            )
        }
        Text(
            text = message,
            style = GuildTheme.typography.bodyCompact,
            color = GuildTheme.colors.textSecondary,
        )
    }
}

@Composable
fun GuildLoadingState(
    message: String,
    modifier: Modifier = Modifier,
) {
    Box(
        modifier = modifier
            .fillMaxWidth()
            .padding(GuildSpacing.S6),
        contentAlignment = Alignment.Center,
    ) {
        Column(
            horizontalAlignment = Alignment.CenterHorizontally,
            verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
        ) {
            CircularProgressIndicator(color = GuildTheme.colors.brandPrimary)
            Text(
                text = message,
                style = GuildTheme.typography.bodyCompact,
                color = GuildTheme.colors.textSecondary,
            )
        }
    }
}

@Composable
fun GuildErrorState(
    message: String,
    retryLabel: String,
    onRetry: () -> Unit,
    modifier: Modifier = Modifier,
) {
    Column(
        modifier = modifier
            .fillMaxWidth()
            .padding(GuildSpacing.S6),
        horizontalAlignment = Alignment.CenterHorizontally,
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        GuildIconImage(
            icon = GuildIcon.ALERT_CRITICAL,
            contentDescription = null,
            modifier = Modifier.size(GuildSpacing.S6),
            tint = GuildTheme.colors.statusCritical,
        )
        Text(
            text = message,
            style = GuildTheme.typography.bodyCompact,
            color = GuildTheme.colors.statusCritical,
        )
        Spacer(modifier = Modifier.height(GuildSpacing.S1))
        Button(onClick = onRetry, shape = GuildRadii.ButtonShape) {
            Text(text = retryLabel, style = GuildTheme.typography.label)
        }
    }
}
