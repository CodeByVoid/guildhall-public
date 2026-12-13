// GuildHallMacCore — P19 Admin · People, accounts and policies 8-tab shell view (WP-184, WP-192,
// WP-193, WP-194, WP-198, WP-199).
// Renders all 8 V6 tabs in exact spec order (with Tab 7 hidden for non-release-manager/non-admin
// roles), all 4 mandatory tab states (Empty, Loading skeleton after 150 ms, Error with Retry +
// Copy details, Read-only), and the audited-change confirmation sheet naming old & new values.

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

public struct AdminPeopleView: View {
    @Bindable public var viewModel: AdminPeopleViewModel
    public let locale: GuildLocale

    public init(viewModel: AdminPeopleViewModel, locale: GuildLocale) {
        self.viewModel = viewModel
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            headerBar

            if viewModel.isTabReadOnly(viewModel.selectedTab) {
                readOnlyBanner
            } else if viewModel.isLeadOnly && (viewModel.selectedTab == .members || viewModel.selectedTab == .budgets) {
                leadScopeBanner
            }

            if let actionError = viewModel.actionError {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.alertCritical.swiftUIImage
                        .foregroundStyle(Color.ghStatusCritical)
                    Text(actionError)
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghStatusCritical)
                    Spacer()
                    Button(MacL10n.string("common.close", locale: locale)) {
                        viewModel.actionError = nil
                    }
                    .buttonStyle(.plain)
                }
                .padding(GuildTokens.Spacing.s3)
                .background(Color.ghStatusCriticalTint)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
            }

            if let notice = viewModel.actionNotice {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.checkCircle.swiftUIImage
                        .foregroundStyle(Color.ghStatusSuccess)
                    Text(notice)
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghStatusSuccess)
                    Spacer()
                    Button(MacL10n.string("common.close", locale: locale)) {
                        viewModel.actionNotice = nil
                    }
                    .buttonStyle(.plain)
                }
                .padding(GuildTokens.Spacing.s3)
                .background(Color.ghStatusSuccessTint)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
            }

            // 8 V6 Tabs in exact spec order (Tab 7 hidden for non-authorized roles)
            tabBar

            // Active tab body with 4 mandatory states (Empty, Loading >150ms skeleton, Error, Read-only)
            tabContainer(for: viewModel.selectedTab)
                .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
        }
        .padding(GuildTokens.Spacing.s6)
        .background(Color.ghSurfaceCanvas)
        .task(id: viewModel.selectedTab) {
            if case .idle = viewModel.tabStates[viewModel.selectedTab] ?? .idle {
                await viewModel.loadTab(viewModel.selectedTab, locale: locale)
            }
        }
        .sheet(item: $viewModel.pendingAuditedChange) { pending in
            auditedChangeConfirmationSheet(pending)
        }
    }

    private var headerBar: some View {
        HStack(alignment: .center, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.p19.title", locale: locale))
                .font(.ghTitleLarge)
                .foregroundStyle(Color.ghTextPrimary)
            Spacer()
            Button {
                Task { await viewModel.loadTab(viewModel.selectedTab, locale: locale) }
            } label: {
                Text(MacL10n.string("common.refresh", locale: locale))
                    .font(.ghLabel)
            }
            .disabled(viewModel.tabStates[viewModel.selectedTab]?.isLoading == true)
        }
    }

    private var readOnlyBanner: some View {
        HStack(spacing: GuildTokens.Spacing.s2) {
            GuildIcon.lock.swiftUIImage
                .foregroundStyle(Color.ghTextSecondary)
            Text(MacL10n.string(
                viewModel.isLeadOnly ? "mac.p19.readOnlyLeadProjects" : "mac.p19.readOnlySelfOnly",
                locale: locale,
                args: [viewModel.readOnlyTooltip(locale: locale)]
            ))
            .font(.ghCaption)
            .foregroundStyle(Color.ghTextSecondary)
        }
        .padding(.horizontal, GuildTokens.Spacing.s3)
        .padding(.vertical, GuildTokens.Spacing.s2)
        .background(Color.ghSurfaceSecondary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
    }

    private var leadScopeBanner: some View {
        HStack(spacing: GuildTokens.Spacing.s2) {
            GuildIcon.alertInfo.swiftUIImage
                .foregroundStyle(Color.ghStatusInfo)
            Text(MacL10n.string("mac.p19.budgets.leadScopeNote", locale: locale))
                .font(.ghCaption)
                .foregroundStyle(Color.ghStatusInfo)
        }
        .padding(.horizontal, GuildTokens.Spacing.s3)
        .padding(.vertical, GuildTokens.Spacing.s2)
        .background(Color.ghStatusInfoTint)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
    }

    private var tabBar: some View {
        ScrollView(.horizontal, showsIndicators: false) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                ForEach(viewModel.visibleTabs) { tab in
                    let isSelected = tab == viewModel.selectedTab
                    Button {
                        viewModel.selectTab(tab)
                    } label: {
                        HStack(spacing: GuildTokens.Spacing.s1) {
                            tabIcon(for: tab).swiftUIImage
                                .font(.ghCaption)
                            Text(MacL10n.string(tab.titleKey, locale: locale))
                                .font(.ghLabel)
                            if viewModel.tabStates[tab]?.isLoading == true {
                                ProgressView().controlSize(.mini)
                            }
                        }
                        .foregroundStyle(isSelected ? Color.ghBrandPrimary : Color.ghTextSecondary)
                        .padding(.horizontal, GuildTokens.Spacing.s3)
                        .padding(.vertical, GuildTokens.Spacing.s2)
                        .background(isSelected ? Color.ghBrandPrimaryTint : Color.ghSurfacePrimary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                        .overlay(
                            RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                                .strokeBorder(isSelected ? Color.ghBrandPrimaryBorder : Color.ghBorderDefault, lineWidth: 1)
                        )
                    }
                    .buttonStyle(.plain)
                }
            }
        }
    }

    @ViewBuilder
    private func tabContainer(for tab: AdminPeopleTab) -> some View {
        let state = viewModel.tabStates[tab] ?? .idle
        switch state {
        case .loading(let showSkeleton):
            AdminTabLoadingSkeletonView(rowCount: showSkeleton ? 4 : 2, locale: locale)
        case .error(_, _, let details):
            AdminTabErrorCardView(
                message: viewModel.formattedErrorMessage(for: tab, locale: locale) ?? "",
                details: details,
                locale: locale,
                onRetry: {
                    Task { await viewModel.loadTab(tab, locale: locale) }
                }
            )
        case .idle, .loaded:
            if tab == .providers {
                // Tab 6 embeds WP-145's existing ProvidersView directly!
                ProvidersView(viewModel: viewModel.providersViewModel, locale: locale)
            } else {
                ScrollView {
                    tabContent(for: tab)
                        .frame(maxWidth: .infinity, alignment: .leading)
                }
            }
        }
    }

    @ViewBuilder
    private func tabContent(for tab: AdminPeopleTab) -> some View {
        switch tab {
        case .members:
            AdminPeopleMembersTabView(viewModel: viewModel, locale: locale)
        case .roles:
            AdminPeopleRolesTabView(viewModel: viewModel, locale: locale)
        case .onduty:
            AdminPeopleOnDutyTabView(viewModel: viewModel, locale: locale)
        case .handovers:
            AdminPeopleHandoversTabView(viewModel: viewModel, locale: locale)
        case .policies:
            AdminPeoplePoliciesTabView(viewModel: viewModel, locale: locale)
        case .providers:
            ProvidersView(viewModel: viewModel.providersViewModel, locale: locale)
        case .signing:
            AdminPeopleSigningTabView(viewModel: viewModel, locale: locale)
        case .budgets:
            AdminPeopleBudgetsTabView(viewModel: viewModel, locale: locale)
        }
    }

    private func auditedChangeConfirmationSheet(_ pending: PendingAuditedChange) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            Text(MacL10n.string("mac.p19.policies.confirm.title", locale: locale))
                .font(.ghTitle)
                .foregroundStyle(Color.ghTextPrimary)

            Text(pending.confirmationText)
                .font(.ghBody)
                .foregroundStyle(Color.ghTextPrimary)

            HStack(spacing: GuildTokens.Spacing.s3) {
                GuildStatusBadge(pending.oldValue, tone: .neutral)
                Text("→")
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghTextSecondary)
                GuildStatusBadge(pending.newValue, tone: .info)
            }

            HStack {
                Spacer()
                Button(MacL10n.string("common.cancel", locale: locale)) {
                    viewModel.cancelPendingAuditedChange()
                }
                Button(MacL10n.string("common.confirm", locale: locale)) {
                    Task { _ = await viewModel.confirmPendingAuditedChange(locale: locale) }
                }
                .disabled(viewModel.isMutating)
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .frame(minWidth: 460)
        .background(Color.ghSurfacePrimary)
    }

    private func tabIcon(for tab: AdminPeopleTab) -> GuildIcon {
        switch tab {
        case .members: return .roles
        case .roles: return .lock
        case .onduty: return .onDuty
        case .handovers: return .handover
        case .policies: return .privacy
        case .providers: return .aiSparkle
        case .signing: return .signing
        case .budgets: return .ledger
        }
    }
}

// MARK: - Token-Backed Role Chip View

/// Renders a scoped V6 role grant chip using the generated `ghChipRole*` design tokens.
public struct AdminRoleChipView: View {
    public let roleName: String
    public let scope: String
    public let locale: GuildLocale

    public init(roleName: String, scope: String = "all", locale: GuildLocale) {
        self.roleName = roleName
        self.scope = scope
        self.locale = locale
    }

    public var body: some View {
        let role = WP180PermissionCatalog.roleFromProtoEnumName(roleName)
        let title = MacL10n.string(WP180PermissionCatalog.roleTitleKey(role), locale: locale)
        let label = (scope.isEmpty || scope == "all") ? title : "\(title) · \(scope)"
        let colors = Self.palette(for: role)

        Text(label)
            .font(.ghMicro)
            .lineLimit(1)
            .foregroundStyle(colors.fg)
            .padding(.horizontal, GuildTokens.Spacing.s2)
            .padding(.vertical, GuildTokens.Spacing.s1)
            .background(colors.bg)
            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
            .overlay(
                RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous)
                    .strokeBorder(colors.border, lineWidth: 1)
            )
    }

    private static func palette(for role: Guildhall_V1_Role) -> (fg: Color, bg: Color, border: Color) {
        switch role {
        case .superAdmin:
            return (.ghChipRoleSuperAdminText, .ghChipRoleSuperAdminBg, .ghChipRoleSuperAdminBorder)
        case .admin:
            return (.ghChipRoleAdminText, .ghChipRoleAdminBg, .ghChipRoleAdminBorder)
        case .executive:
            return (.ghChipRoleExecutiveText, .ghChipRoleExecutiveBg, .ghChipRoleExecutiveBorder)
        case .releaseManager:
            return (.ghChipRoleReleaseManagerText, .ghChipRoleReleaseManagerBg, .ghChipRoleReleaseManagerBorder)
        case .lead, .deptLead:
            return (.ghChipRoleLeadText, .ghChipRoleLeadBg, .ghChipRoleLeadBorder)
        case .developer:
            return (.ghChipRoleDeveloperText, .ghChipRoleDeveloperBg, .ghChipRoleDeveloperBorder)
        case .builder:
            return (.ghChipRoleBuilderText, .ghChipRoleBuilderBg, .ghChipRoleBuilderBorder)
        default:
            return (.ghChipNeutralText, .ghChipNeutralBg, .ghChipNeutralBorder)
        }
    }
}
