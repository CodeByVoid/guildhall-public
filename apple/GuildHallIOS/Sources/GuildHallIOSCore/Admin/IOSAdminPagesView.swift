// GuildHallIOSCore — WP-206 & WP-307 Admin Views:
// - P18 Admin · Hub and operations at Level E (sticky status strip w/ neutral profile chip, search, 5 tabs,
//   ONLY the 5 WP-195 biometric-confirmed emergency actions, every non-emergency control "Continue on desktop")
// - P19 Admin · People, accounts and policies (R — all 8 tabs incl. Members, Roles "Who can do what",
//   On-duty, Handovers, Policies + WP-307 automation policies, Providers, Developer info & signing, Budgets)
// - P20 Admin · Audit log (R).
// Spec: Dev Plan §7.14–§7.15, §9.13, §14.1, WP-195, WP-206, WP-307; Master Plan R29–R36, R44–R50.

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

// MARK: - P18 Admin · Hub and Operations (Level E)

public struct IOSAdminHubLevelEView: View {
    public let initialTab: IOSAdminHubTab
    public let coordinator: IOSAppCoordinator

    @State private var selectedTab: IOSAdminHubTab
    @State private var searchQuery: String = ""

    public init(initialTab: IOSAdminHubTab = .health, coordinator: IOSAppCoordinator) {
        self.initialTab = initialTab
        self.coordinator = coordinator
        self._selectedTab = State(initialValue: initialTab)
    }

    private var locale: GuildLocale { coordinator.locale }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                // Sticky status strip (neutral profile chip "8 GB baseline" / "16 GB" / "24 GB+", memory, disk, UPS, alerts, on-duty)
                statusStrip

                // In-page search across all 5 tabs
                TextField(IOSL10n.string("ios.p18.searchPlaceholder", locale: locale), text: $searchQuery)
                    .font(.ghBody)
                    .padding(GuildTokens.Spacing.s3)
                    .background(Color.ghSurfacePrimary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))
                    .overlay(
                        RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous)
                            .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
                    )

                if let err = coordinator.emergencyController.lastError {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        GuildIcon.alertCritical.swiftUIImage.foregroundStyle(Color.ghStatusCritical)
                        Text(err).font(.ghCaption).foregroundStyle(Color.ghStatusCritical)
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .guildCardStyle()
                }

                // 5 tabs selector
                ScrollView(.horizontal, showsIndicators: false) {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        ForEach(IOSAdminHubTab.allCases) { tab in
                            Button {
                                selectedTab = tab
                            } label: {
                                Text(IOSL10n.string(tab.titleKey, locale: locale))
                                    .font(.ghLabel)
                                    .padding(.horizontal, GuildTokens.Spacing.s3)
                                    .padding(.vertical, GuildTokens.Spacing.s2)
                                    .background(selectedTab == tab ? Color.ghBrandPrimary : Color.ghSurfaceSecondary)
                                    .foregroundStyle(selectedTab == tab ? Color.ghBrandOnPrimary : Color.ghTextPrimary)
                                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                            }
                            .buttonStyle(.plain)
                        }
                    }
                }

                switch selectedTab {
                case .health:
                    healthAndAlertsTab
                case .queue:
                    queueAndNodesTab
                case .storage:
                    storageReadOnlyTab
                case .walls:
                    wallsReadOnlyTab
                case .diagnostics:
                    diagnosticsReadOnlyTab
                }
            }
            .padding(GuildTokens.Spacing.s4)
        }
        .background(Color.ghSurfaceCanvas)
        .navigationTitle(IOSL10n.string("page.p18.title", locale: locale))
        .sheet(
            isPresented: Binding(
                get: { coordinator.emergencyController.pendingAction != nil },
                set: { presented in
                    if !presented { coordinator.emergencyController.cancelConfirmation() }
                }
            )
        ) {
            if let pending = coordinator.emergencyController.pendingAction {
                IOSEmergencyConfirmationSheet(
                    action: pending,
                    coordinator: coordinator
                )
            }
        }
    }

    private var statusStrip: some View {
        let status = coordinator.appStore.hubStatusStore.hubState.status
        let profile = status?.profile ?? HubProfileState(displayName: "8 GB baseline", displayKey: "hub.profile.lean")
        let activeAlertsCount = coordinator.alerts.filter { $0.state != "resolved" }.count
        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                HubProfileChip(profile: profile, locale: locale)
                GuildStatusBadge(
                    "Memory: \(status?.memory?.pressure ?? "normal")",
                    tone: (status?.memory?.pressure ?? "normal") == "normal" ? .neutral : .warning
                )
                GuildStatusBadge(
                    "Disk: \(100 - Int(status?.disk?.usedPercent ?? 48))% free",
                    tone: .neutral
                )
            }
            HStack(spacing: GuildTokens.Spacing.s2) {
                let upsText = (status?.ups?.onBattery == true)
                    ? "UPS: Battery \(status?.ups?.percent ?? 0)%"
                    : ((status?.ups?.present == true) ? "UPS: Mains" : "No UPS")
                GuildStatusBadge(upsText, tone: status?.ups?.onBattery == true ? .critical : .neutral, icon: .upsBattery)
                GuildStatusBadge("\(activeAlertsCount) alerts", tone: activeAlertsCount > 0 ? .warning : .success)
                if let onDuty = status?.onDuty?.primary, !onDuty.name.isEmpty {
                    GuildStatusBadge("On duty: \(onDuty.name)", tone: .info, icon: .onDuty)
                } else {
                    GuildStatusBadge(IOSL10n.string("admin.alerts.noRoster", locale: locale), tone: .warning)
                }
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .guildCardStyle()
    }

    private var healthAndAlertsTab: some View {
        let trimmed = searchQuery.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        let filteredAlerts = coordinator.alerts.filter {
            trimmed.isEmpty || $0.title.lowercased().contains(trimmed) || $0.kind.lowercased().contains(trimmed)
        }
        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            // Emergency Action #1: Acknowledge / Assign alert
            if filteredAlerts.isEmpty {
                let onDutyName = coordinator.appStore.hubStatusStore.hubState.status?.onDuty?.primary?.name ?? coordinator.currentMemberName
                GuildEmptyStateView(
                    icon: .checkCircle,
                    title: IOSL10n.string("admin.alerts.empty", locale: locale, args: [onDutyName])
                )
            } else {
                ForEach(filteredAlerts) { alert in
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        HStack {
                            GuildStatusBadge(alert.severity, tone: alert.severity == "critical" ? .critical : .warning)
                            Text(alert.title).font(.ghHeadline).foregroundStyle(Color.ghTextPrimary)
                            Spacer()
                            GuildStatusBadge(alert.state, tone: .neutral)
                        }
                        if !alert.ackedBy.isEmpty {
                            Text("Acknowledged by \(alert.ackedBy)").font(.ghCaption).foregroundStyle(Color.ghTextSecondary)
                        }
                        if !alert.assignedTo.isEmpty {
                            Text("Assigned to \(alert.assignedTo)").font(.ghCaption).foregroundStyle(Color.ghTextSecondary)
                        }
                        if coordinator.roles.canAckOrAssignAlerts {
                            HStack(spacing: GuildTokens.Spacing.s2) {
                                Button(IOSL10n.string("ios.p18.action.ackAlert", locale: locale)) {
                                    _ = coordinator.emergencyController.requestConfirmation(
                                        for: .ackAlert(alertID: alert.id, alertTitle: alert.title, note: nil),
                                        roles: coordinator.roles,
                                        isOnline: coordinator.isOnline,
                                        locale: locale
                                    )
                                }
                                .font(.ghLabel)

                                Button(IOSL10n.string("ios.p18.action.assignAlert", locale: locale)) {
                                    _ = coordinator.emergencyController.requestConfirmation(
                                        for: .assignAlert(
                                            alertID: alert.id,
                                            alertTitle: alert.title,
                                            toMemberID: "mem_alice",
                                            toMemberName: "Alice Chen",
                                            note: nil
                                        ),
                                        roles: coordinator.roles,
                                        isOnline: coordinator.isOnline,
                                        locale: locale
                                    )
                                }
                                .font(.ghLabel)
                            }
                        }
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .guildCardStyle()
                }
            }

            // Emergency Action #5: Kill switch on/off (release scope `all` requires super_admin!)
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                HStack {
                    GuildIcon.killSwitch.swiftUIImage.foregroundStyle(coordinator.killSwitchOn ? Color.ghStatusCritical : Color.ghTextSecondary)
                    Text("Kill switch (\(coordinator.killSwitchScope))")
                        .font(.ghHeadline)
                    Spacer()
                    GuildStatusBadge(coordinator.killSwitchOn ? "ON" : "OFF", tone: coordinator.killSwitchOn ? .critical : .neutral)
                }
                let nextOn = !coordinator.killSwitchOn
                let action = IOSEmergencyAction.killSwitch(on: nextOn, scope: coordinator.killSwitchScope, reason: "Mobile emergency toggle")
                Button {
                    _ = coordinator.emergencyController.requestConfirmation(
                        for: action,
                        roles: coordinator.roles,
                        isOnline: coordinator.isOnline,
                        locale: locale
                    )
                } label: {
                    Text(action.primaryButtonTitle(locale: locale))
                        .font(.ghLabel)
                        .padding(.horizontal, GuildTokens.Spacing.s3)
                        .padding(.vertical, GuildTokens.Spacing.s2)
                        .background(nextOn ? Color.ghStatusCritical : Color.ghBrandPrimary)
                        .foregroundStyle(Color.ghBrandOnPrimary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
                .buttonStyle(.plain)
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .guildCardStyle()

            // Non-emergency health controls: strictly "Continue on desktop"
            IOSContinueOnDesktopBanner(
                detail: IOSL10n.string("ios.p18.desktopOnlyHint", locale: locale),
                locale: locale
            )
        }
    }

    private var queueAndNodesTab: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            // Emergency Action #2 (Pause/Resume queue) & #3 (Run heavy jobs now)
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                HStack {
                    Text(IOSL10n.string("ios.home.buildQueue", locale: locale)).font(.ghHeadline)
                    Spacer()
                    GuildStatusBadge(
                        coordinator.isQueuePaused ? "Paused" : "Active",
                        tone: coordinator.isQueuePaused ? .warning : .success
                    )
                }
                HStack(spacing: GuildTokens.Spacing.s2) {
                    let queueAction: IOSEmergencyAction = coordinator.isQueuePaused
                        ? .resumeQueue
                        : .pauseQueue(reason: "Mobile emergency pause")
                    Button {
                        _ = coordinator.emergencyController.requestConfirmation(
                            for: queueAction,
                            roles: coordinator.roles,
                            isOnline: coordinator.isOnline,
                            locale: locale
                        )
                    } label: {
                        Text(queueAction.primaryButtonTitle(locale: locale))
                            .font(.ghLabel)
                            .padding(.horizontal, GuildTokens.Spacing.s3)
                            .padding(.vertical, GuildTokens.Spacing.s2)
                            .background(Color.ghStatusWarningTint)
                            .foregroundStyle(Color.ghStatusWarning)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                    .buttonStyle(.plain)

                    let heavyAction = IOSEmergencyAction.runHeavyJobsNow(reason: "Mobile emergency heavy run")
                    Button {
                        _ = coordinator.emergencyController.requestConfirmation(
                            for: heavyAction,
                            roles: coordinator.roles,
                            isOnline: coordinator.isOnline,
                            locale: locale
                        )
                    } label: {
                        Text(heavyAction.primaryButtonTitle(locale: locale))
                            .font(.ghLabel)
                            .padding(.horizontal, GuildTokens.Spacing.s3)
                            .padding(.vertical, GuildTokens.Spacing.s2)
                            .background(Color.ghBrandPrimaryTint)
                            .foregroundStyle(Color.ghBrandPrimary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                    .buttonStyle(.plain)
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .guildCardStyle()

            // Emergency Action #4: Drain / Enable build node
            ForEach(coordinator.buildNodes) { node in
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    HStack {
                        GuildIcon.buildNode.swiftUIImage.foregroundStyle(Color.ghStatusInfo)
                        Text("\(node.name) (\(node.platform))").font(.ghHeadline)
                        Spacer()
                        GuildStatusBadge(node.state, tone: node.enabled ? .success : .warning)
                    }
                    let nodeAction: IOSEmergencyAction = node.enabled
                        ? .drainNode(nodeID: node.id, nodeName: node.name)
                        : .enableNode(nodeID: node.id, nodeName: node.name)
                    Button {
                        _ = coordinator.emergencyController.requestConfirmation(
                            for: nodeAction,
                            roles: coordinator.roles,
                            isOnline: coordinator.isOnline,
                            locale: locale
                        )
                    } label: {
                        Text(nodeAction.primaryButtonTitle(locale: locale))
                            .font(.ghLabel)
                            .padding(.horizontal, GuildTokens.Spacing.s3)
                            .padding(.vertical, GuildTokens.Spacing.s1)
                            .background(Color.ghSurfaceSecondary)
                            .foregroundStyle(Color.ghTextPrimary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                    .buttonStyle(.plain)
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                .guildCardStyle()
            }

            // Read-only cloud runners + exclusive window editor -> Continue on desktop
            ForEach(coordinator.cloudRunners) { runner in
                HStack {
                    GuildIcon.cloudRunner.swiftUIImage.foregroundStyle(Color.ghAccentAi)
                    Text("cloud: \(runner.name) · \(runner.provider)").font(.ghBodyCompact)
                    Spacer()
                    UnlimitedValueView(microAmount: runner.spendCapMicro, locale: locale)
                }
                .guildCardStyle()
            }

            IOSContinueOnDesktopBanner(
                detail: IOSL10n.string("ios.p18.desktopOnlyHint", locale: locale),
                locale: locale
            )
        }
    }

    private var storageReadOnlyTab: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            IOSContinueOnDesktopBanner(
                detail: IOSL10n.string("ios.p26.foreverRetention", locale: locale),
                locale: locale
            )
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                Text("Git archive remote · Off-site backups · Restore drills").font(.ghHeadline)
                Text("Configured and tested from desktop P18 › Storage, archive and backups.").font(.ghCaption).foregroundStyle(Color.ghTextSecondary)
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .guildCardStyle()
        }
    }

    private var wallsReadOnlyTab: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            IOSContinueOnDesktopBanner(locale: locale)
            ForEach(coordinator.wallDevices) { wall in
                HStack {
                    GuildIcon.wall.swiftUIImage.foregroundStyle(Color.ghBrandPrimary)
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        Text(wall.name).font(.ghHeadline)
                        Text("Mode: \(wall.mode) · Scope: \(wall.scope)").font(.ghCaption).foregroundStyle(Color.ghTextSecondary)
                    }
                    Spacer()
                    GuildStatusBadge(wall.appVersion, tone: .neutral)
                }
                .guildCardStyle()
            }
        }
    }

    private var diagnosticsReadOnlyTab: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            IOSContinueOnDesktopBanner(locale: locale)
            ForEach(coordinator.allDiagnostics) { report in
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    HStack {
                        Text("\(report.platform) · \(report.errorCode)").font(.ghHeadline)
                        Spacer()
                        GuildStatusBadge("\(report.appVersion) (\(report.build))", tone: .neutral)
                    }
                    Text(report.topFrame).font(.ghMonoSmall).foregroundStyle(Color.ghTextSecondary)
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                .guildCardStyle()
            }
        }
    }
}

/// Confirmation sheet for P18 Level-E emergency actions naming the exact effect + Face ID/Touch ID/passcode trigger.
public struct IOSEmergencyConfirmationSheet: View {
    public let action: IOSEmergencyAction
    public let coordinator: IOSAppCoordinator

    public init(action: IOSEmergencyAction, coordinator: IOSAppCoordinator) {
        self.action = action
        self.coordinator = coordinator
    }

    private var locale: GuildLocale { coordinator.locale }

    public var body: some View {
        NavigationStack {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                Text(action.primaryButtonTitle(locale: locale))
                    .font(.ghTitleLarge)
                    .foregroundStyle(Color.ghTextPrimary)

                Text(action.effectSentence(locale: locale))
                    .font(.ghBody)
                    .foregroundStyle(Color.ghTextSecondary)

                if action.requiresStopWordConfirmation {
                    let word = IOSL10n.string("ios.p18.kill.confirmWord", locale: locale)
                    TextField(
                        IOSL10n.string("ios.p18.kill.typeWordPrompt", locale: locale, args: [word]),
                        text: Binding(
                            get: { coordinator.emergencyController.typedStopWord },
                            set: { coordinator.emergencyController.typedStopWord = $0 }
                        )
                    )
                    .font(.ghMono)
                    .padding(GuildTokens.Spacing.s3)
                    .background(Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))
                }

                Spacer()

                HStack(spacing: GuildTokens.Spacing.s3) {
                    Button(IOSL10n.string("ios.shell.cancel", locale: locale)) {
                        coordinator.emergencyController.cancelConfirmation()
                    }
                    .font(.ghLabel)

                    Spacer()

                    Button {
                        Task {
                            _ = await coordinator.emergencyController.confirmPendingAction(
                                actorID: coordinator.currentMemberID,
                                actorName: coordinator.currentMemberName,
                                roles: coordinator.roles,
                                isOnline: coordinator.isOnline,
                                locale: locale
                            ) { committedAction, audit in
                                coordinator.applyCommittedEmergencyAction(committedAction, audit: audit)
                            }
                        }
                    } label: {
                        Text(action.primaryButtonTitle(locale: locale))
                            .font(.ghHeadline)
                            .padding(.horizontal, GuildTokens.Spacing.s4)
                            .padding(.vertical, GuildTokens.Spacing.s2)
                            .background(Color.ghBrandPrimary)
                            .foregroundStyle(Color.ghBrandOnPrimary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                    .buttonStyle(.plain)
                    .disabled(coordinator.emergencyController.isExecuting)
                }
            }
            .padding(GuildTokens.Spacing.s4)
            .navigationTitle(IOSL10n.string("ios.shell.emergencyBadge", locale: locale))
        }
    }
}

// MARK: - P19 Admin · People, Accounts & Policies (Read-only, all 8 tabs + WP-307 automation policies)

public struct IOSAdminPeopleReadOnlyView: View {
    public let initialTab: IOSAdminPeopleTab
    public let coordinator: IOSAppCoordinator
    @State private var selectedTab: IOSAdminPeopleTab

    public init(initialTab: IOSAdminPeopleTab = .members, coordinator: IOSAppCoordinator) {
        self.initialTab = initialTab
        self.coordinator = coordinator
        self._selectedTab = State(initialValue: initialTab)
    }

    private var locale: GuildLocale { coordinator.locale }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                IOSContinueOnDesktopBanner(locale: locale)

                ScrollView(.horizontal, showsIndicators: false) {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        ForEach(IOSAdminPeopleTab.allCases) { tab in
                            Button {
                                selectedTab = tab
                            } label: {
                                Text(IOSL10n.string(tab.titleKey, locale: locale))
                                    .font(.ghLabel)
                                    .padding(.horizontal, GuildTokens.Spacing.s3)
                                    .padding(.vertical, GuildTokens.Spacing.s2)
                                    .background(selectedTab == tab ? Color.ghBrandPrimary : Color.ghSurfaceSecondary)
                                    .foregroundStyle(selectedTab == tab ? Color.ghBrandOnPrimary : Color.ghTextPrimary)
                                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                            }
                            .buttonStyle(.plain)
                        }
                    }
                }

                switch selectedTab {
                case .members:
                    ForEach(coordinator.membersDirectory) { member in
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                            HStack {
                                Text(member.name).font(.ghHeadline)
                                if member.isOwner { GuildStatusBadge("Owner", tone: .ai) }
                                Spacer()
                                GuildStatusBadge(member.status, tone: .success)
                            }
                            Text("\(member.feishuEmail) · \(member.department)").font(.ghCaption).foregroundStyle(Color.ghTextSecondary)
                            Text(member.roles.joined(separator: ", ")).font(.ghMonoSmall).foregroundStyle(Color.ghTextMuted)
                        }
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .guildCardStyle()
                    }

                case .roles:
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        Text(IOSL10n.string("ios.p19.whoCanDoWhat", locale: locale))
                            .font(.ghHeadline)
                        ForEach(coordinator.permissionMatrix) { row in
                            HStack {
                                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                                    Text("\(row.area) · \(row.permission)").font(.ghBodyCompact)
                                    Text(row.grantSource).font(.ghCaption).foregroundStyle(Color.ghTextSecondary)
                                }
                                Spacer()
                                GuildStatusBadge(row.allowed ? "Yes" : "No", tone: row.allowed ? .success : .neutral)
                            }
                            .guildCardStyle()
                        }
                    }

                case .onduty:
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        let primary = coordinator.appStore.hubStatusStore.hubState.status?.onDuty?.primary?.name ?? coordinator.currentMemberName
                        Text("On duty now: \(primary)").font(.ghHeadline)
                        Text("Critical alerts escalate after 10 min; warnings after 30 min.").font(.ghCaption).foregroundStyle(Color.ghTextSecondary)
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .guildCardStyle()

                case .handovers:
                    GuildEmptyStateView(icon: .handover, title: IOSL10n.string("admin.handover.empty", locale: locale))

                case .policies:
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        policyRow(key: "turn.queue.merge_same_sender", value: coordinator.mergeSameSenderEnabled ? "On" : "Off")
                        policyRow(key: "privacy.prompt_retention_days", value: "\(coordinator.promptRetentionDays) days")
                        policyRow(key: "privacy.active_time.enabled", value: coordinator.activeTimeEnabled ? "On" : "Off")
                        // WP-307 automation policy rows (read-only)
                        Text(IOSL10n.string("ios.p19.automationPolicies", locale: locale))
                            .font(.ghHeadline)
                            .padding(.top, GuildTokens.Spacing.s2)
                        ForEach(coordinator.automationPolicies) { policy in
                            policyRow(key: policy.title(locale: locale), value: policy.valueSummary)
                        }
                    }

                case .providers:
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        Text("Anthropic / OpenAI · Q22 Terms checked").font(.ghHeadline)
                        Text("Subscription & Multi-Org API modes configured on desktop.").font(.ghCaption).foregroundStyle(Color.ghTextSecondary)
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .guildCardStyle()

                case .signing:
                    ForEach(coordinator.developerAccounts) { acct in
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                            HStack {
                                Text(acct.platform).font(.ghHeadline)
                                Spacer()
                                GuildStatusBadge(acct.status.rawValue, tone: acct.status == .confirmed ? .success : .warning)
                            }
                            Text(acct.accountLabel).font(.ghBodyCompact)
                            Text(acct.detail).font(.ghCaption).foregroundStyle(Color.ghTextSecondary)
                        }
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .guildCardStyle()
                    }

                case .budgets:
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        budgetRow(title: "Organization", amount: coordinator.ledger.organizationBudgetCapMicro)
                        budgetRow(title: "Project", amount: coordinator.ledger.projectBudgetCapMicro)
                        budgetRow(title: "Member", amount: coordinator.ledger.memberBudgetCapMicro)
                    }
                    .guildCardStyle()
                }
            }
            .padding(GuildTokens.Spacing.s4)
        }
        .background(Color.ghSurfaceCanvas)
        .navigationTitle(IOSL10n.string("page.p19.title", locale: locale))
    }

    private func policyRow(key: String, value: String) -> some View {
        HStack {
            Text(key).font(.ghBodyCompact).foregroundStyle(Color.ghTextPrimary)
            Spacer()
            GuildStatusBadge(value, tone: .neutral)
        }
        .guildCardStyle()
    }

    private func budgetRow(title: String, amount: Int64?) -> some View {
        HStack {
            Text(title).font(.ghBodyCompact)
            Spacer()
            UnlimitedValueView(microAmount: amount, locale: locale)
        }
    }
}

// MARK: - P20 Admin · Audit Log (Read-only)

public struct IOSAdminAuditReadOnlyView: View {
    public let coordinator: IOSAppCoordinator

    public init(coordinator: IOSAppCoordinator) {
        self.coordinator = coordinator
    }

    private var locale: GuildLocale { coordinator.locale }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                IOSContinueOnDesktopBanner(locale: locale)
                ForEach(coordinator.auditLogs) { row in
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        HStack {
                            Text(row.action).font(.ghMonoSmall).foregroundStyle(Color.ghBrandPrimary)
                            Spacer()
                            GuildStatusBadge(row.client, tone: .neutral)
                        }
                        Text("\(row.actorName) → \(row.target) · device: \(row.deviceID)")
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                        if !row.detail.isEmpty {
                            Text(row.detail).font(.ghCaption).foregroundStyle(Color.ghTextMuted)
                        }
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .guildCardStyle()
                }
            }
            .padding(GuildTokens.Spacing.s4)
        }
        .background(Color.ghSurfaceCanvas)
        .navigationTitle(IOSL10n.string("page.p20.title", locale: locale))
    }
}
