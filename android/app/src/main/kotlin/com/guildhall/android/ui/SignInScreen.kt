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
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.testTag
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
import com.guildhall.core.l10n.GuildLocale
import com.guildhall.core.l10n.LocalGuildLocale
import com.guildhall.core.l10n.guildString
import com.guildhall.core.l10n.R as L10nR

const val TEST_TAG_SIGNIN_SCREEN = "signin_screen"
const val TEST_TAG_SIGNIN_HUB_INPUT = "signin_hub_input"
const val TEST_TAG_SIGNIN_BUTTON = "signin_feishu_button"
const val TEST_TAG_SIGNIN_SETUP_BUTTON = "signin_open_setup_button"

enum class SignInErrorKind {
    NOT_PROVISIONED,
    DEACTIVATED,
    SESSION_EXPIRED,
    CUSTOM,
}

data class SignInUiState(
    val hubAddress: String = "https://guildhall.tailnet.ts.net",
    val isConnecting: Boolean = false,
    val errorKind: SignInErrorKind? = null,
    val errorDetail: String? = null,
)

/**
 * P01 Sign in with Feishu via Chrome Custom Tabs OAuth PKCE (Dev Plan §2.2, §10.2, §14.1, WP-210).
 */
@Composable
fun SignInScreen(
    state: SignInUiState,
    onHubAddressChange: (String) -> Unit,
    onSignInClick: () -> Unit,
    onOpenSetupProgress: () -> Unit,
    onToggleLocale: (GuildLocale) -> Unit,
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors
    val locale = LocalGuildLocale.current

    Surface(
        modifier = modifier
            .testTag(TEST_TAG_SIGNIN_SCREEN)
            .fillMaxSize(),
        color = colors.surfaceCanvas,
    ) {
        Column(
            modifier = Modifier
                .fillMaxSize()
                .verticalScroll(rememberScrollState())
                .padding(GuildSpacing.S5),
            horizontalAlignment = Alignment.CenterHorizontally,
            verticalArrangement = Arrangement.Center,
        ) {
            Column(
                modifier = Modifier.widthIn(max = 440.dp).fillMaxWidth(),
                verticalArrangement = Arrangement.spacedBy(GuildSpacing.S4),
            ) {
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    horizontalArrangement = Arrangement.SpaceBetween,
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Row(
                        verticalAlignment = Alignment.CenterVertically,
                        horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
                    ) {
                        GuildIconImage(
                            icon = GuildIcon.GUILD_MARK,
                            contentDescription = guildString(L10nR.string.common__app_name),
                            modifier = Modifier.size(GuildSpacing.S8),
                            tint = colors.brandPrimary,
                        )
                        Text(
                            text = guildString(L10nR.string.common__app_name),
                            style = GuildTheme.typography.titleLarge,
                            color = colors.textPrimary,
                        )
                    }
                    TextButton(onClick = { onToggleLocale(locale.toggled()) }) {
                        Text(
                            text = if (locale == GuildLocale.EN) {
                                guildString(L10nR.string.settings__language__zh_hans)
                            } else {
                                guildString(L10nR.string.settings__language__en)
                            },
                            style = GuildTheme.typography.label,
                            color = colors.brandPrimary,
                        )
                    }
                }

                GuildCard(elevated = true) {
                    Text(
                        text = guildString(L10nR.string.page__p01__title),
                        style = GuildTheme.typography.title,
                        color = colors.textPrimary,
                    )
                    Spacer(modifier = Modifier.height(GuildSpacing.S4))

                    OutlinedTextField(
                        value = state.hubAddress,
                        onValueChange = onHubAddressChange,
                        label = {
                            Text(
                                text = guildString(L10nR.string.signin__hub_address),
                                style = GuildTheme.typography.caption,
                            )
                        },
                        singleLine = true,
                        enabled = !state.isConnecting,
                        shape = GuildRadii.InputShape,
                        modifier = Modifier
                            .testTag(TEST_TAG_SIGNIN_HUB_INPUT)
                            .fillMaxWidth(),
                    )

                    if (state.errorKind != null) {
                        Spacer(modifier = Modifier.height(GuildSpacing.S3))
                        val errMsg = when (state.errorKind) {
                            SignInErrorKind.NOT_PROVISIONED -> guildString(L10nR.string.signin__not_provisioned)
                            SignInErrorKind.DEACTIVATED -> guildString(L10nR.string.signin__deactivated)
                            SignInErrorKind.SESSION_EXPIRED -> guildString(L10nR.string.signin__session_expired)
                            SignInErrorKind.CUSTOM -> state.errorDetail.orEmpty()
                        }
                        GuildStatusPill(
                            label = errMsg,
                            tone = GuildBadgeTone.CRITICAL,
                            icon = GuildIcon.ALERT_CRITICAL,
                        )
                    }

                    Spacer(modifier = Modifier.height(GuildSpacing.S4))

                    Button(
                        onClick = onSignInClick,
                        enabled = !state.isConnecting && state.hubAddress.isNotBlank(),
                        shape = GuildRadii.ButtonShape,
                        modifier = Modifier
                            .testTag(TEST_TAG_SIGNIN_BUTTON)
                            .fillMaxWidth()
                            .heightIn(min = 48.dp),
                    ) {
                        if (state.isConnecting) {
                            CircularProgressIndicator(
                                modifier = Modifier.size(GuildSpacing.S4),
                                color = colors.brandOnPrimary,
                            )
                            Spacer(modifier = Modifier.size(GuildSpacing.S2))
                            Text(
                                text = guildString(L10nR.string.signin__connecting),
                                style = GuildTheme.typography.label,
                            )
                        } else {
                            Text(
                                text = guildString(L10nR.string.signin__button),
                                style = GuildTheme.typography.label,
                            )
                        }
                    }

                    Spacer(modifier = Modifier.height(GuildSpacing.S2))

                    TextButton(
                        onClick = onOpenSetupProgress,
                        modifier = Modifier
                            .testTag(TEST_TAG_SIGNIN_SETUP_BUTTON)
                            .align(Alignment.CenterHorizontally)
                            .heightIn(min = 48.dp),
                    ) {
                        Text(
                            text = guildString(R.string.setup_view_progress),
                            style = GuildTheme.typography.label,
                            color = colors.brandPrimary,
                        )
                    }
                }
            }
        }
    }
}
