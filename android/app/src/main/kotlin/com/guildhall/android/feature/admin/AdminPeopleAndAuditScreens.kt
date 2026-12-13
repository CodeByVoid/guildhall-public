package com.guildhall.android.feature.admin

import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.material3.FilterChip
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.unit.dp
import com.guildhall.android.R
import com.guildhall.android.feature.common.RoleBadgePill
import com.guildhall.android.feature.common.V6BuildQueuePresentation
import com.guildhall.core.designsystem.DesktopOnlyBanner
import com.guildhall.core.designsystem.GuildBadgeTone
import com.guildhall.core.designsystem.GuildCard
import com.guildhall.core.designsystem.GuildEmptyState
import com.guildhall.core.designsystem.GuildIcon
import com.guildhall.core.designsystem.GuildSpacing
import com.guildhall.core.designsystem.GuildStatusPill
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.l10n.guildString
import com.guildhall.core.model.HandoverRecord
import com.guildhall.core.model.MemberRecord
import com.guildhall.core.l10n.R as L10nR

const val TEST_TAG_ADMIN_PEOPLE_SCREEN = "p19_admin_people_screen"
const val TEST_TAG_ADMIN_AUDIT_SCREEN = "p20_admin_audit_screen"

enum class AdminPeopleTab(val slug: String) {
    MEMBERS("members"),
    ROLES("roles"),
    ON_DUTY("onduty"),
    HANDOVERS("handovers"),
    POLICIES("policies"),
    PROVIDERS("providers"),
    SIGNING("signing"),
    BUDGETS("budgets");

    companion object {
        fun fromSlug(slug: String?): AdminPeopleTab =
            entries.firstOrNull { it.slug.equals(slug?.trim(), ignoreCase = true) } ?: MEMBERS
    }
}

data class RoleMatrixRowUiItem(
    val capability: String,
    val allowedRoles: String,
)

data class PolicyRowUiItem(
    val key: String,
    val value: String,
    val isAutomationPolicy: Boolean = false,
)

data class ProviderSummaryUiItem(
    val name: String,
    val kind: String,
    val state: String,
)

data class SigningOverviewUiItem(
    val devinfoCommitSha7: String = "—",
    val verifyStatus: String = "passed",
    val windowsProviderLabel: String = "",
    val nextExpirySummary: String = "",
    val developerAccountStatuses: List<Pair<String, String>> = emptyList(),
)

data class BudgetRowUiItem(
    val scopeLabel: String,
    val capMicro: Long? = null, // null = Unlimited (R50)
)

data class AdminPeopleUiState(
    val initialTab: AdminPeopleTab = AdminPeopleTab.MEMBERS,
    val members: List<MemberRecord> = emptyList(),
    val roleMatrix: List<RoleMatrixRowUiItem> = emptyList(),
    val onDutySummary: String = "",
    val handovers: List<HandoverRecord> = emptyList(),
    val policies: List<PolicyRowUiItem> = emptyList(),
    val providers: List<ProviderSummaryUiItem> = emptyList(),
    val signingOverview: SigningOverviewUiItem = SigningOverviewUiItem(),
    val budgets: List<BudgetRowUiItem> = emptyList(),
)

/**
 * P19 Admin · People, accounts and policies (Read-only on Android per Dev Plan §14.1, WP-213 & WP-308):
 * - All 8 read-only tabs: Members, Roles ("Who can do what"), On-duty, Handovers, Policies
 *   (including WP-308 automation policy rows read-only!), Providers and models, Developer info and signing,
 *   and Budgets (`"Unlimited"` default, zero warning banners when caps are null!).
 * - Every mutation disabled with `"Continue on desktop"` / `"请在桌面端继续"`.
 */
@Composable
fun AdminPeopleScreen(
    state: AdminPeopleUiState,
    onBack: (() -> Unit)? = null,
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors
    var activeTab by rememberSaveable(state.initialTab) { mutableStateOf(state.initialTab) }

    LazyColumn(
        modifier = modifier
            .testTag(TEST_TAG_ADMIN_PEOPLE_SCREEN)
            .fillMaxSize(),
        contentPadding = PaddingValues(GuildSpacing.S4),
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        if (onBack != null) {
            item(key = "p19_back") {
                TextButton(onClick = onBack, modifier = Modifier.heightIn(min = 48.dp)) {
                    Text(text = guildString(L10nR.string.common__back), style = GuildTheme.typography.label)
                }
            }
        }

        item(key = "p19_desktop_banner") {
            DesktopOnlyBanner(
                title = guildString(L10nR.string.admin__continue_on_desktop),
                subtitle = guildString(R.string.admin_desktop_only_hint),
            )
        }

        item(key = "p19_tabs") {
            Row(
                modifier = Modifier
                    .fillMaxWidth()
                    .horizontalScroll(rememberScrollState()),
                horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2),
            ) {
                AdminPeopleTab.entries.forEach { tab ->
                    val label = when (tab) {
                        AdminPeopleTab.MEMBERS -> guildString(L10nR.string.admin__p19__tab__members)
                        AdminPeopleTab.ROLES -> guildString(L10nR.string.admin__p19__tab__roles)
                        AdminPeopleTab.ON_DUTY -> guildString(L10nR.string.admin__p19__tab__onduty)
                        AdminPeopleTab.HANDOVERS -> guildString(L10nR.string.admin__p19__tab__handovers)
                        AdminPeopleTab.POLICIES -> guildString(L10nR.string.admin__p19__tab__policies)
                        AdminPeopleTab.PROVIDERS -> guildString(L10nR.string.admin__p19__tab__providers)
                        AdminPeopleTab.SIGNING -> guildString(L10nR.string.admin__p19__tab__signing)
                        AdminPeopleTab.BUDGETS -> guildString(L10nR.string.admin__p19__tab__budgets)
                    }
                    FilterChip(
                        selected = activeTab == tab,
                        onClick = { activeTab = tab },
                        label = { Text(label) },
                    )
                }
            }
        }

        when (activeTab) {
            AdminPeopleTab.MEMBERS -> {
                items(items = state.members, key = { "mem_${it.id}" }) { member ->
                    GuildCard(modifier = Modifier.fillMaxWidth()) {
                        Row(
                            modifier = Modifier.fillMaxWidth(),
                            horizontalArrangement = Arrangement.SpaceBetween,
                            verticalAlignment = Alignment.CenterVertically,
                        ) {
                            Column(modifier = Modifier.weight(1f)) {
                                Text(text = member.name, style = GuildTheme.typography.headline, color = colors.textPrimary)
                                Text(text = member.departmentName.ifBlank { member.id }, style = GuildTheme.typography.caption, color = colors.textSecondary)
                            }
                            RoleBadgePill(roleSlug = V6BuildQueuePresentation.resolveEffectiveRoleSlug(member))
                        }
                    }
                }
            }

            AdminPeopleTab.ROLES -> {
                item(key = "p19_roles_matrix_header") {
                    Text(
                        text = guildString(L10nR.string.admin__roles__matrix),
                        style = GuildTheme.typography.headline,
                        color = colors.textPrimary,
                    )
                }
                items(items = state.roleMatrix, key = { "rm_${it.capability}" }) { row ->
                    GuildCard(modifier = Modifier.fillMaxWidth()) {
                        Text(text = row.capability, style = GuildTheme.typography.headline, color = colors.textPrimary)
                        Text(text = row.allowedRoles, style = GuildTheme.typography.bodyCompact, color = colors.textSecondary)
                    }
                }
            }

            AdminPeopleTab.ON_DUTY -> {
                item(key = "p19_onduty_card") {
                    GuildCard(modifier = Modifier.fillMaxWidth()) {
                        Text(text = guildString(L10nR.string.admin__onduty__now), style = GuildTheme.typography.headline, color = colors.textPrimary)
                        Spacer(modifier = Modifier.height(GuildSpacing.S1))
                        Text(
                            text = state.onDutySummary.ifBlank { guildString(L10nR.string.admin__onduty__empty) },
                            style = GuildTheme.typography.bodyCompact,
                            color = colors.textSecondary,
                        )
                    }
                }
            }

            AdminPeopleTab.HANDOVERS -> {
                if (state.handovers.isEmpty()) {
                    item(key = "p19_handovers_empty") {
                        GuildEmptyState(message = guildString(L10nR.string.admin__handover__empty), icon = GuildIcon.HANDOVER)
                    }
                } else {
                    items(items = state.handovers, key = { "ho_${it.handoverId}" }) { ho ->
                        GuildCard(modifier = Modifier.fillMaxWidth()) {
                            Text(text = "${ho.memberId} · ${ho.openItems} open", style = GuildTheme.typography.headline, color = colors.textPrimary)
                        }
                    }
                }
            }

            AdminPeopleTab.POLICIES -> {
                val generalPolicies = state.policies.filter { !it.isAutomationPolicy }
                val autoPolicies = state.policies.filter { it.isAutomationPolicy }
                items(items = generalPolicies, key = { "pol_${it.key}" }) { pol ->
                    GuildCard(modifier = Modifier.fillMaxWidth()) {
                        Row(
                            modifier = Modifier.fillMaxWidth(),
                            horizontalArrangement = Arrangement.SpaceBetween,
                            verticalAlignment = Alignment.CenterVertically,
                        ) {
                            Text(text = pol.key, style = GuildTheme.typography.monoSmall, color = colors.textPrimary, modifier = Modifier.weight(1f))
                            GuildStatusPill(label = pol.value, tone = GuildBadgeTone.NEUTRAL)
                        }
                    }
                }
                // WP-308 Phase 3: Automation policies read-only rows
                item(key = "p19_auto_policies_header") {
                    Text(
                        text = guildString(R.string.admin_p19_automation_policies),
                        style = GuildTheme.typography.headline,
                        color = colors.textPrimary,
                    )
                }
                items(items = autoPolicies, key = { "apol_${it.key}" }) { pol ->
                    GuildCard(modifier = Modifier.fillMaxWidth()) {
                        Row(
                            modifier = Modifier.fillMaxWidth(),
                            horizontalArrangement = Arrangement.SpaceBetween,
                            verticalAlignment = Alignment.CenterVertically,
                        ) {
                            Text(text = pol.key, style = GuildTheme.typography.monoSmall, color = colors.textPrimary, modifier = Modifier.weight(1f))
                            GuildStatusPill(label = pol.value, tone = GuildBadgeTone.INFO, icon = GuildIcon.AUTOMATION)
                        }
                    }
                }
            }

            AdminPeopleTab.PROVIDERS -> {
                items(items = state.providers, key = { "prov_${it.name}" }) { prov ->
                    GuildCard(modifier = Modifier.fillMaxWidth()) {
                        Row(
                            modifier = Modifier.fillMaxWidth(),
                            horizontalArrangement = Arrangement.SpaceBetween,
                            verticalAlignment = Alignment.CenterVertically,
                        ) {
                            Column {
                                Text(text = prov.name, style = GuildTheme.typography.headline, color = colors.textPrimary)
                                Text(text = prov.kind, style = GuildTheme.typography.caption, color = colors.textSecondary)
                            }
                            GuildStatusPill(label = prov.state, tone = GuildBadgeTone.SUCCESS)
                        }
                    }
                }
            }

            AdminPeopleTab.SIGNING -> {
                item(key = "p19_signing_overview") {
                    val s = state.signingOverview
                    GuildCard(modifier = Modifier.fillMaxWidth()) {
                        Text(
                            text = guildString(L10nR.string.admin__p19__tab__signing),
                            style = GuildTheme.typography.headline,
                            color = colors.textPrimary,
                        )
                        Spacer(modifier = Modifier.height(GuildSpacing.S2))
                        Text(
                            text = guildString(L10nR.string.run__detail__devinfo_commit, s.devinfoCommitSha7),
                            style = GuildTheme.typography.monoSmall,
                            color = colors.textPrimary,
                        )
                        if (s.windowsProviderLabel.isNotBlank()) {
                            Spacer(modifier = Modifier.height(GuildSpacing.S1))
                            Text(
                                text = guildString(L10nR.string.settings__signing__windows_provider, s.windowsProviderLabel),
                                style = GuildTheme.typography.bodyCompact,
                                color = colors.textSecondary,
                            )
                        }
                        if (s.nextExpirySummary.isNotBlank()) {
                            Spacer(modifier = Modifier.height(GuildSpacing.S1))
                            Text(text = s.nextExpirySummary, style = GuildTheme.typography.bodyCompact, color = colors.textSecondary)
                        }
                        for ((platform, statusText) in s.developerAccountStatuses) {
                            Spacer(modifier = Modifier.height(GuildSpacing.S1))
                            Row(
                                modifier = Modifier.fillMaxWidth(),
                                horizontalArrangement = Arrangement.SpaceBetween,
                            ) {
                                Text(text = platform, style = GuildTheme.typography.label, color = colors.textPrimary)
                                GuildStatusPill(label = statusText, tone = GuildBadgeTone.INFO, icon = GuildIcon.SIGNING)
                            }
                        }
                    }
                }
            }

            AdminPeopleTab.BUDGETS -> {
                item(key = "p19_budget_note") {
                    Text(
                        text = guildString(R.string.admin_p19_budget_unlimited_note),
                        style = GuildTheme.typography.bodyCompact,
                        color = colors.textSecondary,
                    )
                }
                items(items = state.budgets, key = { "bud_${it.scopeLabel}" }) { row ->
                    GuildCard(modifier = Modifier.fillMaxWidth()) {
                        Row(
                            modifier = Modifier.fillMaxWidth(),
                            horizontalArrangement = Arrangement.SpaceBetween,
                            verticalAlignment = Alignment.CenterVertically,
                        ) {
                            Text(text = row.scopeLabel, style = GuildTheme.typography.headline, color = colors.textPrimary)
                            GuildStatusPill(
                                label = row.capMicro?.let(V6BuildQueuePresentation::formatMicroUsd)
                                    ?: guildString(L10nR.string.budget__unlimited),
                                tone = GuildBadgeTone.NEUTRAL,
                            )
                        }
                    }
                }
            }
        }
    }
}

data class AuditEventUiItem(
    val id: String,
    val seq: Long,
    val action: String,
    val actorName: String,
    val target: String,
    val client: String = "",
    val deviceId: String = "",
    val reauthKind: String = "",
    val timestampLabel: String = "",
)

data class AdminAuditUiState(
    val chainVerified: Boolean = true,
    val events: List<AuditEventUiItem> = emptyList(),
)

/**
 * P20 Admin · Audit log (Read-only on Android per Dev Plan §14.1, WP-213):
 * - Displays read-only filterable audit events including v6 emergency action audit fields
 *   (`client`, `device_id`, `reauth_kind`), chain verification badge, and `"Continue on desktop"`.
 */
@Composable
fun AdminAuditScreen(
    state: AdminAuditUiState,
    onBack: (() -> Unit)? = null,
    modifier: Modifier = Modifier,
) {
    val colors = GuildTheme.colors
    var actionFilter by rememberSaveable { mutableStateOf("") }
    var actorFilter by rememberSaveable { mutableStateOf("") }

    val filtered = state.events.filter { evt ->
        (actionFilter.isBlank() || evt.action.contains(actionFilter.trim(), ignoreCase = true)) &&
            (actorFilter.isBlank() || evt.actorName.contains(actorFilter.trim(), ignoreCase = true))
    }

    LazyColumn(
        modifier = modifier
            .testTag(TEST_TAG_ADMIN_AUDIT_SCREEN)
            .fillMaxSize(),
        contentPadding = PaddingValues(GuildSpacing.S4),
        verticalArrangement = Arrangement.spacedBy(GuildSpacing.S3),
    ) {
        if (onBack != null) {
            item(key = "p20_back") {
                TextButton(onClick = onBack, modifier = Modifier.heightIn(min = 48.dp)) {
                    Text(text = guildString(L10nR.string.common__back), style = GuildTheme.typography.label)
                }
            }
        }

        item(key = "p20_desktop_banner") {
            DesktopOnlyBanner(
                title = guildString(L10nR.string.admin__continue_on_desktop),
                subtitle = guildString(R.string.admin_p20_export_desktop),
            )
        }

        item(key = "p20_chain_and_filters") {
            Column(verticalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                GuildStatusPill(
                    label = if (state.chainVerified) {
                        guildString(L10nR.string.audit__verify__ok)
                    } else {
                        guildString(L10nR.string.audit__verify__failed, "0")
                    },
                    tone = if (state.chainVerified) GuildBadgeTone.SUCCESS else GuildBadgeTone.CRITICAL,
                    icon = GuildIcon.CHECK_CIRCLE,
                )
                Row(horizontalArrangement = Arrangement.spacedBy(GuildSpacing.S2)) {
                    OutlinedTextField(
                        value = actionFilter,
                        onValueChange = { actionFilter = it },
                        label = { Text(guildString(L10nR.string.audit__filter__action)) },
                        singleLine = true,
                        modifier = Modifier.weight(1f),
                    )
                    OutlinedTextField(
                        value = actorFilter,
                        onValueChange = { actorFilter = it },
                        label = { Text(guildString(L10nR.string.audit__filter__actor)) },
                        singleLine = true,
                        modifier = Modifier.weight(1f),
                    )
                }
            }
        }

        if (filtered.isEmpty()) {
            item(key = "p20_empty") {
                GuildEmptyState(message = guildString(L10nR.string.audit__empty), icon = GuildIcon.ADMIN)
            }
        } else {
            items(items = filtered, key = { "aud_${it.id}_${it.seq}" }) { evt ->
                GuildCard(modifier = Modifier.fillMaxWidth()) {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.SpaceBetween,
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Text(text = evt.action, style = GuildTheme.typography.monoSmall, color = colors.textPrimary)
                        Text(text = evt.timestampLabel, style = GuildTheme.typography.caption, color = colors.textMuted)
                    }
                    Spacer(modifier = Modifier.height(GuildSpacing.S1))
                    Text(
                        text = "${evt.actorName} → ${evt.target}",
                        style = GuildTheme.typography.bodyCompact,
                        color = colors.textSecondary,
                    )
                    val meta = listOf(evt.client, evt.deviceId, evt.reauthKind).filter { it.isNotBlank() }.joinToString(" · ")
                    if (meta.isNotBlank()) {
                        Text(text = meta, style = GuildTheme.typography.monoSmall, color = colors.textMuted)
                    }
                }
            }
        }
    }
}
