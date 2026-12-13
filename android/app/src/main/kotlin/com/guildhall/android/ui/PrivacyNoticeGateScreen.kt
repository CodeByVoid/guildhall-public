package com.guildhall.android.ui

import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.Button
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.unit.dp
import com.guildhall.android.R
import com.guildhall.core.data.stores.PrivacyGateState
import com.guildhall.core.designsystem.GuildBadgeTone
import com.guildhall.core.designsystem.GuildCard
import com.guildhall.core.designsystem.GuildErrorState
import com.guildhall.core.designsystem.GuildIcon
import com.guildhall.core.designsystem.GuildIconImage
import com.guildhall.core.designsystem.GuildLoadingState
import com.guildhall.core.designsystem.GuildRadii
import com.guildhall.core.designsystem.GuildSpacing
import com.guildhall.core.designsystem.GuildStatusPill
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.l10n.GuildFormatters
import com.guildhall.core.l10n.GuildLocale
import com.guildhall.core.l10n.LocalGuildLocale
import com.guildhall.core.l10n.ProvideGuildLocale
import com.guildhall.core.l10n.guildString
import com.guildhall.core.l10n.R as L10nR

const val TEST_TAG_PRIVACY_GATE = "privacy_notice_gate"
const val TEST_TAG_PRIVACY_LANG_TOGGLE = "privacy_language_toggle"
const val TEST_TAG_PRIVACY_ACK_BUTTON = "privacy_ack_button"
const val TEST_TAG_PRIVACY_BODY = "privacy_notice_body"

/**
 * Mandatory V6 Privacy Notice Gate (Dev Plan §7.16, Master Plan C27 CR13, Q17, R38, WP-210):
 * - Blocks Home on first sign-in and whenever `GetPrivacyNotice` returns a newer notice version.
 * - Includes language toggle (`Show in English` / `显示中文`) switching the displayed notice language.
 * - Has a SINGLE primary acknowledgement button ("I have read this" / "我已阅读") with NO decline
 *   and NO close/dismiss path.
 * - Displays `"Questions? Contact {admin}"`.
 */
@Composable
fun PrivacyNoticeGateScreen(
    state: PrivacyGateState,
    promptRetentionDays: Int = 90,
    onAcknowledge: () -> Unit,
    onRetry: () -> Unit,
    modifier: Modifier = Modifier,
) {
    val initialLocale = LocalGuildLocale.current
    var displayLocale by remember(initialLocale) { mutableStateOf(initialLocale) }

    ProvideGuildLocale(locale = displayLocale) {
        val colors = GuildTheme.colors
        Scaffold(
            modifier = modifier
                .testTag(TEST_TAG_PRIVACY_GATE)
                .fillMaxSize(),
            containerColor = colors.surfaceCanvas,
            bottomBar = {
                if (state is PrivacyGateState.NeedsAck) {
                    Surface(
                        color = colors.surfacePrimary,
                        shadowElevation = GuildElevationTokens.BottomBar,
                    ) {
                        Column(
                            modifier = Modifier
                                .fillMaxWidth()
                                .padding(horizontal = GuildSpacing.S5, vertical = GuildSpacing.S4),
                            verticalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                        ) {
                            if (!state.submitError.isNullOrBlank()) {
                                GuildStatusPill(
                                    label = guildString(L10nR.string.privacy__notice__not_saved),
                                    tone = GuildBadgeTone.CRITICAL,
                                    icon = GuildIcon.ALERT_CRITICAL,
                                )
                            }
                            Button(
                                onClick = onAcknowledge,
                                enabled = !state.isSubmitting,
                                shape = GuildRadii.ButtonShape,
                                modifier = Modifier
                                    .testTag(TEST_TAG_PRIVACY_ACK_BUTTON)
                                    .fillMaxWidth()
                                    .heightIn(min = 48.dp),
                            ) {
                                if (state.isSubmitting) {
                                    CircularProgressIndicator(
                                        modifier = Modifier.size(GuildSpacing.S4),
                                        color = colors.brandOnPrimary,
                                    )
                                    Spacer(modifier = Modifier.size(GuildSpacing.S2))
                                }
                                Text(
                                    text = guildString(L10nR.string.privacy__notice__ack),
                                    style = GuildTheme.typography.label,
                                )
                            }
                        }
                    }
                }
            },
        ) { innerPadding ->
            Column(
                modifier = Modifier
                    .fillMaxSize()
                    .padding(innerPadding)
                    .verticalScroll(rememberScrollState())
                    .padding(GuildSpacing.S5),
                horizontalAlignment = Alignment.CenterHorizontally,
            ) {
                Column(
                    modifier = Modifier.widthIn(max = 600.dp).fillMaxWidth(),
                    verticalArrangement = Arrangement.spacedBy(GuildSpacing.S4),
                ) {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.SpaceBetween,
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Row(
                            verticalAlignment = Alignment.CenterVertically,
                            horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
                            modifier = Modifier.weight(1f),
                        ) {
                            GuildIconImage(
                                icon = GuildIcon.PRIVACY,
                                contentDescription = null,
                                modifier = Modifier.size(GuildSpacing.S6),
                                tint = colors.brandPrimary,
                            )
                            Text(
                                text = guildString(L10nR.string.privacy__notice__title),
                                style = GuildTheme.typography.title,
                                color = colors.textPrimary,
                            )
                        }
                        OutlinedButton(
                            onClick = { displayLocale = displayLocale.toggled() },
                            shape = GuildRadii.ButtonShape,
                            modifier = Modifier
                                .testTag(TEST_TAG_PRIVACY_LANG_TOGGLE)
                                .heightIn(min = 48.dp),
                        ) {
                            Text(
                                text = if (displayLocale == GuildLocale.EN) {
                                    guildString(R.string.privacy_toggle_zh)
                                } else {
                                    guildString(R.string.privacy_toggle_en)
                                },
                                style = GuildTheme.typography.label,
                            )
                        }
                    }

                    when (state) {
                        PrivacyGateState.Unknown,
                        PrivacyGateState.Loading -> {
                            GuildLoadingState(message = guildString(L10nR.string.privacy__notice__loading))
                        }

                        is PrivacyGateState.Error -> {
                            GuildErrorState(
                                message = guildString(L10nR.string.privacy__notice__load_error),
                                retryLabel = guildString(L10nR.string.common__retry),
                                onRetry = onRetry,
                            )
                        }

                        is PrivacyGateState.NeedsAck -> {
                            val notice = state.notice
                            val shortDate = if (notice.publishedAtMs > 0L) {
                                GuildFormatters.formatShortDate(notice.publishedAtMs, displayLocale)
                            } else {
                                ""
                            }
                            Text(
                                text = guildString(L10nR.string.privacy__notice__version, notice.version, shortDate),
                                style = GuildTheme.typography.caption,
                                color = colors.textMuted,
                            )

                            val bodyText = when (displayLocale) {
                                GuildLocale.ZH_HANS -> notice.textZh.ifBlank { notice.textEn }
                                GuildLocale.EN -> notice.textEn.ifBlank { notice.textZh }
                            }
                            if (bodyText.isNotBlank()) {
                                GuildCard {
                                    Text(
                                        text = bodyText,
                                        style = GuildTheme.typography.body,
                                        color = colors.textPrimary,
                                        modifier = Modifier.testTag(TEST_TAG_PRIVACY_BODY),
                                    )
                                }
                            }

                            GuildCard {
                                Text(
                                    text = guildString(L10nR.string.privacy__notice__recorded),
                                    style = GuildTheme.typography.headline,
                                    color = colors.textPrimary,
                                )
                                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                                Text(
                                    text = guildString(L10nR.string.privacy__notice__item__active_time),
                                    style = GuildTheme.typography.bodyCompact,
                                    color = colors.textSecondary,
                                )
                                HorizontalDivider(
                                    modifier = Modifier.padding(vertical = GuildSpacing.S2),
                                    color = colors.borderSubtle,
                                )
                                Text(
                                    text = guildString(L10nR.string.privacy__notice__item__prompts, promptRetentionDays),
                                    style = GuildTheme.typography.bodyCompact,
                                    color = colors.textSecondary,
                                )
                                HorizontalDivider(
                                    modifier = Modifier.padding(vertical = GuildSpacing.S2),
                                    color = colors.borderSubtle,
                                )
                                Text(
                                    text = guildString(L10nR.string.privacy__notice__item__crash),
                                    style = GuildTheme.typography.bodyCompact,
                                    color = colors.textSecondary,
                                )
                            }

                            GuildCard {
                                Text(
                                    text = guildString(L10nR.string.privacy__notice__never),
                                    style = GuildTheme.typography.headline,
                                    color = colors.textPrimary,
                                )
                                Spacer(modifier = Modifier.height(GuildSpacing.S2))
                                Text(
                                    text = guildString(L10nR.string.privacy__notice__never__list),
                                    style = GuildTheme.typography.bodyCompact,
                                    color = colors.textSecondary,
                                )
                            }

                            Text(
                                text = guildString(L10nR.string.privacy__notice__contact, notice.contactAdminName),
                                style = GuildTheme.typography.bodyCompact,
                                color = colors.textMuted,
                            )
                        }

                        is PrivacyGateState.Acked -> Unit
                    }
                }
            }
        }
    }
}

private object GuildElevationTokens {
    val BottomBar = com.guildhall.core.designsystem.GuildElevation.Md
}
