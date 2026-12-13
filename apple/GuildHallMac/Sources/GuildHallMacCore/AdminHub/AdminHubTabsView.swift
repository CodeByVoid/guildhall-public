// GuildHallMacCore — Concrete SwiftUI content views for all 5 P18 Admin · Hub and operations tabs:
// 1. Health and alerts (Alert Inbox, Hub Profile, Hermes & Executors, Locks, Missed schedules, UPS, Kill switch, Watchdog)
// 2. Queue and nodes (Build queue controls, Exclusive window slot, Run heavy jobs now, Build nodes + Add node, Cloud runners slot)
// 3. Storage, archive and backups (Disk gauges, Clean-up runs & folders/unsaved worktrees, Swap wear warning, WP-189 slots)
// 4. Walls (Paired wall devices, 8 GB hub notice, empty state, WP-320 slot)
// 5. Diagnostics (Grouped client errors + symbolicated detail, Admin master switch & retention 7..365, Hub logs export)

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI
#if canImport(AppKit)
import AppKit
#endif

// MARK: - Tab 1: Health and alerts

public struct AdminHealthTabView: View {
    @Bindable public var viewModel: AdminHubViewModel
    public let locale: GuildLocale

    @State private var selectedProfileOverride: Guildhall_V1_ProfileName = .unspecified
    @State private var profileReason: String = ""
    @State private var showRestartConfirm: Bool = false
    @State private var alertPendingResolve: AlertRecord?
    @State private var resolveNoteDraft: String = ""
    @State private var alertPendingAssign: AlertRecord?
    @State private var selectedAssigneeID: String = ""
    @State private var alertPendingNote: AlertRecord?
    @State private var alertNoteDraft: String = ""
    @State private var showKillSwitchConfirm: Bool = false
    @State private var killSwitchScope: String = "all"
    @State private var killSwitchIncludeBuildIntake: Bool = false
    @State private var killSwitchReason: String = ""

    public init(viewModel: AdminHubViewModel, locale: GuildLocale) {
        self.viewModel = viewModel
        self.locale = locale
    }

    private var readOnlyTip: String { viewModel.readOnlyTooltip(locale: locale) }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            alertInboxSection
            hubProfileSection
            hermesAndExecutorsSection
            locksSection
            missedSchedulesSection
            powerAndUPSSection
            killSwitchSection
            watchdogEventsSection
        }
        .confirmationDialog(
            MacL10n.string("mac.admin.profile.restartConfirmTitle", locale: locale),
            isPresented: $showRestartConfirm,
            titleVisibility: .visible
        ) {
            Button(MacL10n.string("mac.admin.profile.restartNow", locale: locale), role: .destructive) {
                Task { await viewModel.confirmRestartGuildd(reason: "Confirmed profile restart from P18") }
            }
            Button(MacL10n.string("common.cancel", locale: locale), role: .cancel) {}
        } message: {
            Text(MacL10n.string("mac.admin.profile.restartConfirmBody", locale: locale))
        }
        .sheet(item: $alertPendingResolve) { alert in
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                Text(MacL10n.string("admin.alerts.resolve", locale: locale))
                    .font(.ghTitle)
                Text(MacL10n.string("alert.kind.\(alert.kind)", locale: locale))
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghTextSecondary)
                TextField(
                    MacL10n.string("mac.admin.alerts.resolveNotePlaceholder", locale: locale),
                    text: $resolveNoteDraft
                )
                .textFieldStyle(.roundedBorder)
                HStack {
                    Spacer()
                    Button(MacL10n.string("common.cancel", locale: locale)) { alertPendingResolve = nil }
                    Button(MacL10n.string("admin.alerts.resolve", locale: locale)) {
                        let note = resolveNoteDraft
                        alertPendingResolve = nil
                        resolveNoteDraft = ""
                        Task { await viewModel.resolveAlert(alertID: alert.id, note: note) }
                    }
                }
            }
            .padding(GuildTokens.Spacing.s6)
            .frame(minWidth: 420)
        }
        .sheet(item: $alertPendingAssign) { alert in
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                Text(MacL10n.string("admin.alerts.assign", locale: locale))
                    .font(.ghTitle)
                Picker("", selection: $selectedAssigneeID) {
                    ForEach(viewModel.assignableAdmins, id: \.memberID) { admin in
                        Text(admin.name).tag(admin.memberID)
                    }
                }
                HStack {
                    Spacer()
                    Button(MacL10n.string("common.cancel", locale: locale)) { alertPendingAssign = nil }
                    Button(MacL10n.string("common.confirm", locale: locale)) {
                        let target = selectedAssigneeID.isEmpty ? (viewModel.assignableAdmins.first?.memberID ?? "") : selectedAssigneeID
                        alertPendingAssign = nil
                        if !target.isEmpty {
                            Task { await viewModel.assignAlert(alertID: alert.id, toMemberID: target) }
                        }
                    }
                }
            }
            .padding(GuildTokens.Spacing.s6)
            .frame(minWidth: 380)
        }
        .sheet(item: $alertPendingNote) { alert in
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                Text(MacL10n.string("admin.alerts.note", locale: locale))
                    .font(.ghTitle)
                TextField(
                    MacL10n.string("mac.admin.alerts.notePlaceholder", locale: locale),
                    text: $alertNoteDraft
                )
                .textFieldStyle(.roundedBorder)
                HStack {
                    Spacer()
                    Button(MacL10n.string("common.cancel", locale: locale)) { alertPendingNote = nil }
                    Button(MacL10n.string("common.save", locale: locale)) {
                        let note = alertNoteDraft
                        alertPendingNote = nil
                        alertNoteDraft = ""
                        Task { await viewModel.addAlertNote(alertID: alert.id, note: note) }
                    }
                }
            }
            .padding(GuildTokens.Spacing.s6)
            .frame(minWidth: 420)
        }
        .confirmationDialog(
            MacL10n.string("mac.admin.killSwitch.confirmTitle", locale: locale),
            isPresented: $showKillSwitchConfirm,
            titleVisibility: .visible
        ) {
            let currentlyOn = viewModel.effectiveHubStatus.killSwitch?.on ?? false
            Button(
                MacL10n.string(currentlyOn ? "mac.admin.killSwitch.disable" : "mac.admin.killSwitch.enable", locale: locale),
                role: .destructive
            ) {
                Task {
                    await viewModel.toggleKillSwitch(
                        on: !currentlyOn,
                        scope: killSwitchScope,
                        includeBuildIntake: killSwitchIncludeBuildIntake,
                        reason: killSwitchReason.isEmpty ? "Toggled from P18" : killSwitchReason
                    )
                }
            }
            Button(MacL10n.string("common.cancel", locale: locale), role: .cancel) {}
        } message: {
            Text(MacL10n.string("mac.admin.killSwitch.confirmBody", locale: locale))
        }
    }

    private var alertInboxSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                Text(MacL10n.string("admin.alerts.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                Picker("", selection: $viewModel.alertStateFilter) {
                    Text(MacL10n.string("mac.admin.alerts.filter.open", locale: locale)).tag(AlertInboxStateFilter.open)
                    Text(MacL10n.string("admin.alerts.state.acked", locale: locale)).tag(AlertInboxStateFilter.acknowledged)
                    Text(MacL10n.string("admin.alerts.state.resolved", locale: locale)).tag(AlertInboxStateFilter.resolved)
                    Text(MacL10n.string("mac.admin.alerts.filter.mine", locale: locale)).tag(AlertInboxStateFilter.mine)
                    Text(MacL10n.string("mac.admin.alerts.filter.all", locale: locale)).tag(AlertInboxStateFilter.all)
                }
                .pickerStyle(.segmented)
                .frame(maxWidth: 440)
            }

            HStack(spacing: GuildTokens.Spacing.s2) {
                Picker("", selection: $viewModel.alertSeverityFilter) {
                    Text(MacL10n.string("mac.admin.alerts.filter.allSeverities", locale: locale)).tag("")
                    Text(MacL10n.string("admin.alerts.severity.critical", locale: locale)).tag(Guildhall_V1_AlertSeverity.critical.protoEnumName)
                    Text(MacL10n.string("admin.alerts.severity.warning", locale: locale)).tag(Guildhall_V1_AlertSeverity.warning.protoEnumName)
                    Text(MacL10n.string("admin.alerts.severity.info", locale: locale)).tag(Guildhall_V1_AlertSeverity.info.protoEnumName)
                }
                .frame(maxWidth: 180)

                TextField(
                    MacL10n.string("mac.admin.alerts.filter.kindPlaceholder", locale: locale),
                    text: $viewModel.alertKindFilter
                )
                .textFieldStyle(.roundedBorder)
                .frame(maxWidth: 220)
            }

            if viewModel.filteredAlerts.isEmpty {
                let onDutyName = viewModel.effectiveHubStatus.onDuty?.primary?.name ?? ""
                let emptyText = onDutyName.isEmpty
                    ? MacL10n.string("admin.alerts.noRoster", locale: locale)
                    : MacL10n.string("admin.alerts.empty", locale: locale, args: [onDutyName])
                Text(emptyText)
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
                    .padding(.vertical, GuildTokens.Spacing.s2)
            } else {
                ForEach(viewModel.filteredAlerts) { alert in
                    alertRow(alert)
                }
            }
        }
        .guildCardStyle()
    }

    private func alertRow(_ alert: AlertRecord) -> some View {
        let sevTone: GuildBadgeTone = switch alert.severity {
        case Guildhall_V1_AlertSeverity.critical.protoEnumName: .critical
        case Guildhall_V1_AlertSeverity.warning.protoEnumName: .warning
        default: .info
        }
        let isHighlighted = viewModel.highlightedItemID == alert.id

        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildStatusBadge(alert.severity, tone: sevTone, icon: sevTone == .critical ? .alertCritical : .alertWarning)
                Text(MacL10n.string("alert.kind.\(alert.kind)", locale: locale))
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghTextPrimary)
                if alert.count > 1 {
                    GuildStatusBadge("×\(alert.count)", tone: .neutral)
                }
                GuildStatusBadge(alert.state, tone: .neutral)
                Spacer()
                if !alert.subjectRef.isEmpty {
                    Text(alert.subjectRef)
                        .font(.ghMonoSmall)
                        .foregroundStyle(Color.ghTextSecondary)
                }
            }

            HStack(spacing: GuildTokens.Spacing.s3) {
                let firstSeen = GuildL10n.formatClockTime(unixMs: alert.createdAt, locale: locale, use24Hour: viewModel.appStore.clock24h)
                let lastSeen = GuildL10n.formatClockTime(unixMs: alert.lastSeenAt, locale: locale, use24Hour: viewModel.appStore.clock24h)
                Text(MacL10n.string("mac.admin.alerts.seenRange", locale: locale, args: [firstSeen, lastSeen]))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
                if let routed = alert.routedTo?.name, !routed.isEmpty {
                    Text(MacL10n.string("mac.admin.alerts.routedTo", locale: locale, args: [routed]))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                }
                if let assigned = alert.assignedTo?.name, !assigned.isEmpty {
                    Text(MacL10n.string("mac.admin.alerts.assignedTo", locale: locale, args: [assigned]))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghBrandPrimary)
                }
            }

            if !alert.note.isEmpty {
                Text(alert.note)
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            }

            HStack(spacing: GuildTokens.Spacing.s2) {
                Button(MacL10n.string("admin.alerts.ack", locale: locale)) {
                    Task { await viewModel.acknowledgeAlert(alertID: alert.id) }
                }
                .disabled(viewModel.isReadOnly || viewModel.isMutating)
                .help(viewModel.isReadOnly ? readOnlyTip : "")

                Button(MacL10n.string("admin.alerts.assign", locale: locale)) {
                    selectedAssigneeID = viewModel.assignableAdmins.first?.memberID ?? ""
                    alertPendingAssign = alert
                }
                .disabled(viewModel.isReadOnly || viewModel.isMutating)
                .help(viewModel.isReadOnly ? readOnlyTip : "")

                Button(MacL10n.string("admin.alerts.note", locale: locale)) {
                    alertNoteDraft = alert.note
                    alertPendingNote = alert
                }
                .disabled(viewModel.isReadOnly || viewModel.isMutating)
                .help(viewModel.isReadOnly ? readOnlyTip : "")

                Button(MacL10n.string("admin.alerts.resolve", locale: locale)) {
                    resolveNoteDraft = ""
                    alertPendingResolve = alert
                }
                .disabled(viewModel.isReadOnly || viewModel.isMutating)
                .help(viewModel.isReadOnly ? readOnlyTip : "")
            }
        }
        .padding(GuildTokens.Spacing.s3)
        .background(isHighlighted ? Color.ghBrandPrimaryTint : Color.ghSurfaceSecondary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                .strokeBorder(isHighlighted ? Color.ghBrandPrimaryBorder : Color.ghBorderSubtle, lineWidth: 1)
        )
    }

    private var hubProfileSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                Text(MacL10n.string("mac.admin.profile.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                if let profile = viewModel.effectiveHubStatus.profile {
                    HubProfileChip(profile: profile, locale: locale)
                    if profile.restartNeeded {
                        GuildStatusBadge(MacL10n.string("mac.admin.profile.restartNeeded", locale: locale), tone: .warning, icon: .alertWarning)
                    }
                }
            }

            HStack(spacing: GuildTokens.Spacing.s2) {
                Picker("", selection: $selectedProfileOverride) {
                    Text(MacL10n.string("mac.admin.profile.auto", locale: locale)).tag(Guildhall_V1_ProfileName.unspecified)
                    Text(MacL10n.string("hub.profile.lean", locale: locale)).tag(Guildhall_V1_ProfileName.lean)
                    Text(MacL10n.string("hub.profile.standard", locale: locale)).tag(Guildhall_V1_ProfileName.standard)
                    Text(MacL10n.string("hub.profile.plus", locale: locale)).tag(Guildhall_V1_ProfileName.plus)
                }
                .frame(maxWidth: 200)
                .disabled(viewModel.isReadOnly)

                TextField(MacL10n.string("mac.setup.s2.overrideReason", locale: locale), text: $profileReason)
                    .textFieldStyle(.roundedBorder)
                    .disabled(viewModel.isReadOnly)

                Button(MacL10n.string("common.save", locale: locale)) {
                    Task {
                        await viewModel.setHubProfile(
                            name: selectedProfileOverride,
                            reason: profileReason.isEmpty ? "Updated from P18" : profileReason
                        )
                    }
                }
                .disabled(viewModel.isReadOnly || viewModel.isMutating)
                .help(viewModel.isReadOnly ? readOnlyTip : "")

                Button(MacL10n.string("mac.admin.profile.restartNow", locale: locale)) {
                    showRestartConfirm = true
                }
                .disabled(viewModel.isReadOnly || viewModel.isMutating)
                .help(viewModel.isReadOnly ? readOnlyTip : "")
            }
        }
        .guildCardStyle()
    }

    private var hermesAndExecutorsSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                Text(MacL10n.string("mac.admin.executors.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                GuildStatusBadge(
                    "Hermes \(viewModel.hermesProcesses.count)/\(viewModel.hermesCap)",
                    tone: .neutral
                )
                GuildStatusBadge(
                    "Slots \(viewModel.executors.count)/\(viewModel.executorSlotsTotal)",
                    tone: .neutral
                )
            }

            if viewModel.hermesProcesses.isEmpty && viewModel.executors.isEmpty {
                Text(MacL10n.string("mac.admin.executors.empty", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            } else {
                ForEach(viewModel.executors) { exec in
                    HStack {
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                            Text("\(exec.backend) · slot \(exec.slot) · PID \(exec.pid)")
                                .font(.ghLabel)
                                .foregroundStyle(Color.ghTextPrimary)
                            Text(exec.threadID.isEmpty ? exec.profile : exec.threadID)
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                        }
                        Spacer()
                        Button(MacL10n.string("mac.admin.executors.stop", locale: locale), role: .destructive) {
                            Task { await viewModel.stopExecutor(executorID: exec.id) }
                        }
                        .disabled(viewModel.isReadOnly || viewModel.isMutating)
                        .help(viewModel.isReadOnly ? readOnlyTip : "")
                    }
                    .padding(GuildTokens.Spacing.s2)
                    .background(Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
            }
        }
        .guildCardStyle()
    }

    private var locksSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            Text(MacL10n.string("mac.admin.locks.title", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)
            if viewModel.locks.isEmpty {
                Text(MacL10n.string("mac.admin.locks.empty", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            } else {
                ForEach(viewModel.locks) { lock in
                    HStack {
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                            Text("\(lock.resource) · #\(lock.fencingToken)")
                                .font(.ghLabel)
                                .foregroundStyle(Color.ghTextPrimary)
                            Text(lock.holderMemberName.isEmpty ? lock.holderTurnID : lock.holderMemberName)
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                        }
                        Spacer()
                        if lock.expired {
                            GuildStatusBadge(MacL10n.string("mac.project.locks.expired", locale: locale), tone: .warning)
                            Button(MacL10n.string("mac.admin.locks.releaseExpired", locale: locale)) {
                                Task { await viewModel.releaseExpiredLock(lock) }
                            }
                            .disabled(viewModel.isReadOnly || viewModel.isMutating)
                            .help(viewModel.isReadOnly ? readOnlyTip : "")
                        } else {
                            GuildStatusBadge(MacL10n.string("mac.project.locks.held", locale: locale), tone: .info)
                        }
                    }
                    .padding(GuildTokens.Spacing.s2)
                    .background(Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
            }
        }
        .guildCardStyle()
    }

    private var missedSchedulesSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            Text(MacL10n.string("mac.admin.missed.title", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)
            if viewModel.missedJobs.isEmpty {
                Text(MacL10n.string("mac.admin.missed.empty", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            } else {
                ForEach(viewModel.missedJobs) { job in
                    HStack {
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                            Text(job.job)
                                .font(.ghLabel)
                                .foregroundStyle(Color.ghTextPrimary)
                            Text(job.reason)
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                        }
                        Spacer()
                        Button(MacL10n.string("mac.admin.missed.runNow", locale: locale)) {
                            Task { await viewModel.runMissedJob(job) }
                        }
                        .disabled(viewModel.isReadOnly || viewModel.isMutating)
                        .help(viewModel.isReadOnly ? readOnlyTip : "")
                    }
                    .padding(GuildTokens.Spacing.s2)
                    .background(Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
            }
        }
        .guildCardStyle()
    }

    private var powerAndUPSSection: some View {
        let strip = viewModel.statusStripSnapshot(locale: locale)
        return HStack {
            GuildIcon.upsBattery.swiftUIImage
                .foregroundStyle(Color.ghTextSecondary)
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                Text(MacL10n.string("mac.admin.power.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Text(strip.upsLabel)
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            }
            Spacer()
            GuildStatusBadge(strip.upsLabel, tone: strip.upsTone, icon: .upsBattery)
        }
        .guildCardStyle()
    }

    private var killSwitchSection: some View {
        let ks = viewModel.effectiveHubStatus.killSwitch
        let isOn = ks?.on ?? false
        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack {
                GuildIcon.killSwitch.swiftUIImage
                    .foregroundStyle(isOn ? Color.ghStatusCritical : Color.ghTextSecondary)
                Text(MacL10n.string("mac.admin.killSwitch.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                GuildStatusBadge(
                    MacL10n.string(isOn ? "mac.admin.killSwitch.stateOn" : "mac.admin.killSwitch.stateOff", locale: locale),
                    tone: isOn ? .critical : .neutral
                )
            }
            HStack(spacing: GuildTokens.Spacing.s2) {
                TextField(MacL10n.string("mac.admin.killSwitch.reasonPlaceholder", locale: locale), text: $killSwitchReason)
                    .textFieldStyle(.roundedBorder)
                    .disabled(viewModel.isReadOnly)
                Toggle(MacL10n.string("mac.admin.killSwitch.includeBuilds", locale: locale), isOn: $killSwitchIncludeBuildIntake)
                    .disabled(viewModel.isReadOnly)
                Button(
                    MacL10n.string(isOn ? "mac.admin.killSwitch.disable" : "mac.admin.killSwitch.enable", locale: locale),
                    role: .destructive
                ) {
                    showKillSwitchConfirm = true
                }
                .disabled(viewModel.isReadOnly || viewModel.isMutating)
                .help(viewModel.isReadOnly ? readOnlyTip : "")
            }
        }
        .guildCardStyle()
    }

    private var watchdogEventsSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            Text(MacL10n.string("mac.admin.watchdog.title", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)
            if viewModel.watchdogEvents.isEmpty {
                Text(MacL10n.string("mac.admin.watchdog.empty", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            } else {
                ForEach(viewModel.watchdogEvents) { event in
                    HStack {
                        GuildStatusBadge(event.severity, tone: event.severity == "critical" ? .critical : .warning)
                        Text(event.summary)
                            .font(.ghBodyCompact)
                            .foregroundStyle(Color.ghTextPrimary)
                        Spacer()
                        Text(GuildL10n.formatShortDate(unixMs: event.atMs, locale: locale))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                    }
                }
            }
        }
        .guildCardStyle()
    }
}

// MARK: - Tab 2: Queue and nodes

public struct AdminQueueTabView: View {
    @Bindable public var viewModel: AdminHubViewModel
    public let locale: GuildLocale
    public let slots: AdminHubSlotOverrides

    @State private var showPauseConfirm: Bool = false
    @State private var showRunHeavyConfirm: Bool = false
    @State private var showAddNodeSheet: Bool = false
    @State private var activeNodeWizard: BuildNodeWizardViewModel?

    public init(viewModel: AdminHubViewModel, locale: GuildLocale, slots: AdminHubSlotOverrides) {
        self.viewModel = viewModel
        self.locale = locale
        self.slots = slots
    }

    private var readOnlyTip: String { viewModel.readOnlyTooltip(locale: locale) }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            buildQueueSection
            exclusiveWindowSection
            buildNodesSection
            cloudRunnersSection
        }
        .confirmationDialog(
            MacL10n.string(viewModel.queuePaused ? "mac.builds.workspace.resumeQueue" : "mac.builds.workspace.pauseQueue", locale: locale),
            isPresented: $showPauseConfirm,
            titleVisibility: .visible
        ) {
            Button(MacL10n.string("common.confirm", locale: locale)) {
                Task {
                    if viewModel.queuePaused {
                        await viewModel.resumeQueue()
                    } else {
                        await viewModel.pauseQueue(reason: "Paused from P18")
                    }
                }
            }
            Button(MacL10n.string("common.cancel", locale: locale), role: .cancel) {}
        } message: {
            Text(MacL10n.string(viewModel.queuePaused ? "admin.queue.resume.confirm" : "admin.queue.pause.confirm", locale: locale))
        }
        .confirmationDialog(
            MacL10n.string("admin.window.runNow.confirmTitle", locale: locale),
            isPresented: $showRunHeavyConfirm,
            titleVisibility: .visible
        ) {
            Button(MacL10n.string("admin.window.runNow", locale: locale)) {
                Task { await viewModel.runHeavyJobsNow() }
            }
            Button(MacL10n.string("common.cancel", locale: locale), role: .cancel) {}
        } message: {
            Text(MacL10n.string("admin.heavy.confirm", locale: locale))
        }
        .sheet(isPresented: $showAddNodeSheet) {
            if let wizard = activeNodeWizard {
                AdminBuildNodeWizardView(
                    wizard: wizard,
                    locale: locale,
                    onFinished: { node in
                        if let node {
                            viewModel.registerNodeFromWizard(node)
                        }
                        showAddNodeSheet = false
                    },
                    onDismiss: {
                        showAddNodeSheet = false
                    }
                )
            }
        }
    }

    private var buildQueueSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                Text(MacL10n.string("mac.builds.workspace.queueTitle", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                if viewModel.queuePaused {
                    GuildStatusBadge(
                        MacL10n.string("mac.builds.workspace.queuePausedBy", locale: locale, args: [viewModel.queuePausedBy.isEmpty ? "Admin" : viewModel.queuePausedBy]),
                        tone: .warning
                    )
                }
                Spacer()
                Button(MacL10n.string(viewModel.queuePaused ? "mac.builds.workspace.resumeQueue" : "mac.builds.workspace.pauseQueue", locale: locale)) {
                    showPauseConfirm = true
                }
                .disabled(viewModel.isReadOnly || viewModel.isMutating)
                .help(viewModel.isReadOnly ? readOnlyTip : "")
            }

            if viewModel.queueJobs.isEmpty {
                Text(MacL10n.string("admin.queue.empty", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            } else {
                ForEach(viewModel.queueJobs) { job in
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                            Text("\(job.id) · \(job.kind) · \(job.projectID)")
                                .font(.ghLabel)
                                .foregroundStyle(Color.ghTextPrimary)
                            let routeLabel = job.route?.label.isEmpty == false
                                ? (job.route?.label ?? "")
                                : (job.route?.kind ?? "hub")
                            Text("\(job.state) · \(routeLabel) · \(job.priority)")
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                        }
                        Spacer()
                        Button(MacL10n.string("mac.admin.queue.promote", locale: locale)) {
                            Task { await viewModel.reorderJob(jobID: job.id, priority: .p0) }
                        }
                        .disabled(viewModel.isReadOnly || viewModel.isMutating)
                        .help(viewModel.isReadOnly ? readOnlyTip : "")

                        Button(MacL10n.string("common.cancel", locale: locale), role: .destructive) {
                            Task { await viewModel.cancelJob(jobID: job.id) }
                        }
                        .disabled(viewModel.isReadOnly || viewModel.isMutating)
                        .help(viewModel.isReadOnly ? readOnlyTip : "")
                    }
                    .padding(GuildTokens.Spacing.s2)
                    .background(viewModel.highlightedItemID == job.id ? Color.ghBrandPrimaryTint : Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
            }
        }
        .guildCardStyle()
    }

    private var exclusiveWindowSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                GuildIcon.exclusiveWindow.swiftUIImage
                    .foregroundStyle(Color.ghBrandPrimary)
                Text(MacL10n.string("admin.window.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                Button(MacL10n.string("admin.window.runNow", locale: locale)) {
                    showRunHeavyConfirm = true
                }
                .disabled(viewModel.isReadOnly || viewModel.isMutating)
                .help(viewModel.isReadOnly ? readOnlyTip : "")
            }

            // Dynamic {start}/{end}/{countdown} display (ZERO hardcoded 01:00 or 05:00!)
            Text(viewModel.exclusiveWindowSummaryLine(locale: locale))
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghTextSecondary)

            if let manualLine = viewModel.manualHeavyWindowLine(locale: locale) {
                GuildStatusBadge(manualLine, tone: .info, icon: .clockEta)
            }

            if let customSlot = slots.exclusiveWindowSlot {
                customSlot()
            } else {
                AdminExclusiveWindowEditorView(viewModel: viewModel, locale: locale)
            }
        }
        .guildCardStyle()
    }

    private var buildNodesSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                GuildIcon.buildNode.swiftUIImage
                    .foregroundStyle(Color.ghBrandPrimary)
                Text(MacL10n.string("admin.nodes.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                Button(MacL10n.string("admin.nodes.add", locale: locale)) {
                    activeNodeWizard = viewModel.makeBuildNodeWizardViewModel()
                    showAddNodeSheet = true
                }
                .disabled(viewModel.isReadOnly || viewModel.isMutating)
                .help(viewModel.isReadOnly ? readOnlyTip : "")
            }

            if let customWizard = slots.addNodeWizardSlot {
                customWizard()
            }

            if viewModel.mergedNodes.isEmpty {
                let win = viewModel.effectiveHubStatus.window
                let emptyText = (win != nil && !win!.start.isEmpty && !win!.end.isEmpty)
                    ? MacL10n.string("admin.nodes.emptyLean", locale: locale, args: [win!.start, win!.end])
                    : MacL10n.string("mac.admin.nodes.empty", locale: locale)
                Text(emptyText)
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            } else {
                ForEach(viewModel.mergedNodes) { node in
                    nodeRow(node)
                }
            }
        }
        .guildCardStyle()
    }

    private func nodeRow(_ node: BuildNodeRecord) -> some View {
        let isOnline = node.state == Guildhall_V1_NodeState.online.protoEnumName
        let isDraining = node.state == Guildhall_V1_NodeState.draining.protoEnumName
        let jobsRun = viewModel.nodeJobsRunByID[node.id] ?? 0

        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                Text(node.name)
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghTextPrimary)
                GuildStatusBadge(
                    node.state,
                    tone: isOnline ? .success : (isDraining ? .warning : .neutral)
                )
                GuildStatusBadge("\(node.os) · \(node.arch)", tone: .neutral)
                GuildStatusBadge(
                    MacL10n.string("mac.admin.nodes.jobsRun", locale: locale, args: [String(jobsRun)]),
                    tone: .info
                )
                Spacer()
                Button(MacL10n.string(isDraining ? "common.enable" : "admin.nodes.drain", locale: locale)) {
                    Task { await viewModel.drainOrEnableNode(node, enable: isDraining) }
                }
                .disabled(viewModel.isReadOnly || viewModel.isMutating)
                .help(viewModel.isReadOnly ? readOnlyTip : "")
            }

            if !node.capabilities.isEmpty {
                Text(node.capabilities.joined(separator: " · "))
                    .font(.ghMonoSmall)
                    .foregroundStyle(Color.ghTextSecondary)
            }

            HStack(spacing: GuildTokens.Spacing.s4) {
                Toggle(
                    MacL10n.string("admin.nodes.overflow", locale: locale),
                    isOn: Binding(
                        get: { node.overflow },
                        set: { next in Task { await viewModel.toggleNodeOverflow(node, overflow: next) } }
                    )
                )
                .disabled(viewModel.isReadOnly || viewModel.isMutating)
                .help(viewModel.isReadOnly ? readOnlyTip : "")

                Toggle(
                    MacL10n.string("admin.nodes.trustedSigning", locale: locale),
                    isOn: Binding(
                        get: { node.trustedSigning },
                        set: { next in Task { await viewModel.toggleNodeTrustedSigning(node, trustedSigning: next) } }
                    )
                )
                .disabled(!viewModel.isSuperAdmin || viewModel.isMutating)
                .help(!viewModel.isSuperAdmin ? readOnlyTip : "")
            }
        }
        .padding(GuildTokens.Spacing.s3)
        .background(viewModel.highlightedItemID == node.id ? Color.ghBrandPrimaryTint : Color.ghSurfaceSecondary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
    }

    private var cloudRunnersSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack {
                GuildIcon.cloudRunner.swiftUIImage
                    .foregroundStyle(Color.ghBrandPrimary)
                Text(MacL10n.string("admin.cloud.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
            }
            if let customSlot = slots.cloudRunnersSlot {
                customSlot()
            } else {
                AdminCloudRunnersSectionView(viewModel: viewModel, locale: locale)
            }
        }
        .guildCardStyle()
    }
}

// MARK: - Tab 3: Storage, archive and backups

public struct AdminStorageTabView: View {
    @Bindable public var viewModel: AdminHubViewModel
    public let locale: GuildLocale
    public let slots: AdminHubSlotOverrides

    public init(viewModel: AdminHubViewModel, locale: GuildLocale, slots: AdminHubSlotOverrides) {
        self.viewModel = viewModel
        self.locale = locale
        self.slots = slots
    }

    private var readOnlyTip: String { viewModel.readOnlyTooltip(locale: locale) }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            diskGaugeCard
            if viewModel.isSwapWearWarningVisible {
                swapWearWarningCard
            }
            cleanupRunsCard
            foldersAndWorktreesCard
            archiveRemoteSlotCard
            backupTargetsSlotCard
        }
    }

    private var diskGaugeCard: some View {
        let disk = viewModel.effectiveHubStatus.disk
        let usedPct = Double(disk?.usedPercent ?? 0) / 100.0
        let freeGB = Double(disk?.freeBytes ?? 0) / 1_073_741_824.0
        let diskClass = viewModel.effectiveHubStatus.profile?.diskClass ?? "small"

        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack {
                Text(MacL10n.string("mac.admin.storage.diskTitle", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                GuildStatusBadge(
                    MacL10n.string("mac.admin.strip.disk", locale: locale, args: [String(disk?.usedPercent ?? 0), diskClass]),
                    tone: (disk?.level ?? 0) >= 3 ? .critical : .neutral
                )
            }
            ProgressView(value: min(max(usedPct, 0), 1))
            Text(MacL10n.string("mac.admin.storage.freeSpace", locale: locale, args: [String(format: "%.1f", freeGB)]))
                .font(.ghCaption)
                .foregroundStyle(Color.ghTextSecondary)
        }
        .guildCardStyle()
    }

    private var swapWearWarningCard: some View {
        let swapGB = Double(viewModel.effectiveHubStatus.memory?.swapWritesTodayBytes ?? 0) / 1_073_741_824.0
        return HStack(spacing: GuildTokens.Spacing.s3) {
            GuildIcon.alertWarning.swiftUIImage
                .foregroundStyle(Color.ghStatusWarning)
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                Text(MacL10n.string("mac.admin.storage.swapWearTitle", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghStatusWarning)
                Text(MacL10n.string("mac.admin.storage.swapWearBody", locale: locale, args: [String(format: "%.1f", swapGB)]))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            }
            Spacer()
        }
        .padding(GuildTokens.Spacing.s4)
        .background(Color.ghStatusWarningTint)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                .strokeBorder(Color.ghStatusWarningBorder, lineWidth: 1)
        )
    }

    private var cleanupRunsCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                Text(MacL10n.string("mac.admin.storage.cleanupTitle", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                Button(MacL10n.string("mac.admin.storage.runCleanup", locale: locale)) {
                    Task { await viewModel.runCleanupNow(level: 1) }
                }
                .disabled(viewModel.isReadOnly || viewModel.isMutating)
                .help(viewModel.isReadOnly ? readOnlyTip : "")
            }

            if viewModel.cleanupRuns.isEmpty {
                Text(MacL10n.string("mac.admin.storage.cleanupEmpty", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            } else {
                ForEach(viewModel.cleanupRuns) { run in
                    HStack {
                        Text("L\(run.level) · \(run.trigger)")
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghTextPrimary)
                        Spacer()
                        let freedMB = Double(run.freedBytes) / 1_048_576.0
                        Text(String(format: "%.0f MiB · %d", freedMB, run.items))
                            .font(.ghMonoSmall)
                            .foregroundStyle(Color.ghTextSecondary)
                    }
                    .padding(GuildTokens.Spacing.s2)
                    .background(Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
            }
        }
        .guildCardStyle()
    }

    private var foldersAndWorktreesCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.admin.storage.foldersTitle", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)
            Text(MacL10n.string("mac.setup.s5.denyListNote", locale: locale))
                .font(.ghCaption)
                .foregroundStyle(Color.ghTextSecondary)

            ForEach(viewModel.largestFolders) { folder in
                HStack {
                    Text(folder.path)
                        .font(.ghMonoSmall)
                        .foregroundStyle(Color.ghTextPrimary)
                    if folder.protectedByDenyList {
                        GuildStatusBadge(MacL10n.string("mac.admin.storage.protected", locale: locale), tone: .info)
                    }
                    Spacer()
                    Text(String(format: "%.1f GiB", Double(folder.sizeBytes) / 1_073_741_824.0))
                        .font(.ghMonoSmall)
                        .foregroundStyle(Color.ghTextSecondary)
                }
            }

            if !viewModel.unsavedWorktrees.isEmpty {
                Text(MacL10n.string("mac.admin.storage.unsavedWorktrees", locale: locale))
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghTextPrimary)
                ForEach(viewModel.unsavedWorktrees) { wt in
                    HStack {
                        Text("\(wt.projectName) · \(wt.branch)")
                            .font(.ghBodyCompact)
                            .foregroundStyle(Color.ghTextPrimary)
                        Spacer()
                        GuildStatusBadge("\(wt.modifiedFiles)", tone: .warning)
                    }
                }
            }
        }
        .guildCardStyle()
    }

    private var archiveRemoteSlotCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                GuildIcon.archive.swiftUIImage
                    .foregroundStyle(Color.ghBrandPrimary)
                Text(MacL10n.string("admin.storage.archive.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
            }
            if let customSlot = slots.archiveRemoteSlot {
                customSlot()
            } else {
                AdminArchiveRemoteEditorView(viewModel: viewModel, locale: locale)
            }
        }
        .guildCardStyle()
    }

    private var backupTargetsSlotCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            if let customSlot = slots.backupTargetsSlot {
                HStack {
                    GuildIcon.backup.swiftUIImage
                        .foregroundStyle(Color.ghBrandPrimary)
                    Text(MacL10n.string("admin.storage.backup.title", locale: locale))
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghTextPrimary)
                    Spacer()
                }
                customSlot()
            } else {
                AdminBackupTargetsSectionView(viewModel: viewModel, locale: locale)
            }
        }
        .guildCardStyle()
    }
}

// MARK: - Tab 4: Walls

public struct AdminWallsTabView: View {
    @Bindable public var viewModel: AdminHubViewModel
    public let locale: GuildLocale
    public let slots: AdminHubSlotOverrides

    public init(viewModel: AdminHubViewModel, locale: GuildLocale, slots: AdminHubSlotOverrides) {
        self.viewModel = viewModel
        self.locale = locale
        self.slots = slots
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            if let customSlot = slots.wallsPanelSlot {
                customSlot()
            } else {
                AdminWallDevicesView(viewModel: viewModel, locale: locale)
            }
        }
    }
}

// MARK: - Tab 5: Diagnostics

public struct AdminDiagnosticsTabView: View {
    @Bindable public var viewModel: AdminHubViewModel
    public let locale: GuildLocale

    @State private var retentionDraft: Int = 90
    @State private var showMasterOffConfirm: Bool = false
    @State private var showRetentionConfirm: Bool = false

    public init(viewModel: AdminHubViewModel, locale: GuildLocale) {
        self.viewModel = viewModel
        self.locale = locale
    }

    private var readOnlyTip: String { viewModel.readOnlyTooltip(locale: locale) }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            policyCard
            hubLogsExportCard
            clientErrorsCard
        }
        .onAppear {
            retentionDraft = Int(viewModel.diagnosticsPolicy.retentionDays)
        }
        .confirmationDialog(
            MacL10n.string("admin.diag.masterSwitch", locale: locale),
            isPresented: $showMasterOffConfirm,
            titleVisibility: .visible
        ) {
            Button(MacL10n.string("common.disable", locale: locale), role: .destructive) {
                Task {
                    await viewModel.saveDiagnosticsPolicy(
                        crashReportsEnabled: false,
                        retentionDays: viewModel.diagnosticsPolicy.retentionDays
                    )
                }
            }
            Button(MacL10n.string("common.cancel", locale: locale), role: .cancel) {}
        } message: {
            Text(MacL10n.string("admin.diagnostics.masterOff.confirm", locale: locale))
        }
        .confirmationDialog(
            MacL10n.string("common.save", locale: locale),
            isPresented: $showRetentionConfirm,
            titleVisibility: .visible
        ) {
            Button(MacL10n.string("common.confirm", locale: locale)) {
                Task {
                    await viewModel.saveDiagnosticsPolicy(
                        crashReportsEnabled: viewModel.diagnosticsPolicy.crashReportsEnabled,
                        retentionDays: Int32(retentionDraft)
                    )
                }
            }
            Button(MacL10n.string("common.cancel", locale: locale), role: .cancel) {}
        } message: {
            Text(MacL10n.string(
                "mac.admin.diag.retentionConfirm",
                locale: locale,
                args: [String(viewModel.diagnosticsPolicy.retentionDays), String(retentionDraft)]
            ))
        }
        .sheet(item: $viewModel.selectedClientErrorGroup) { group in
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                HStack {
                    Text(group.sample.errorCode.isEmpty ? group.stackHash : group.sample.errorCode)
                        .font(.ghTitle)
                    Spacer()
                    Button(MacL10n.string("common.close", locale: locale)) {
                        viewModel.selectedClientErrorGroup = nil
                    }
                }
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildStatusBadge("×\(group.count)", tone: .warning)
                    GuildStatusBadge(group.platforms.joined(separator: ", "), tone: .neutral)
                    GuildStatusBadge(group.appVersions.joined(separator: ", "), tone: .info)
                    if group.sample.symbolicated {
                        GuildStatusBadge(MacL10n.string("mac.admin.diag.symbolicated", locale: locale), tone: .success)
                    }
                }
                ScrollView {
                    Text(group.sample.stack)
                        .font(.ghMonoSmall)
                        .textSelection(.enabled)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .padding(GuildTokens.Spacing.s3)
                }
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
            }
            .padding(GuildTokens.Spacing.s6)
            .frame(minWidth: 560, minHeight: 380)
        }
    }

    private var policyCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string("admin.diag.masterSwitch", locale: locale))
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghTextPrimary)
                    Text(MacL10n.string("admin.diag.retention", locale: locale, args: [String(viewModel.diagnosticsPolicy.retentionDays)]))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                }
                Spacer()
                Toggle(
                    "",
                    isOn: Binding(
                        get: { viewModel.diagnosticsPolicy.crashReportsEnabled },
                        set: { next in
                            if !next {
                                showMasterOffConfirm = true
                            } else {
                                Task {
                                    await viewModel.saveDiagnosticsPolicy(
                                        crashReportsEnabled: true,
                                        retentionDays: viewModel.diagnosticsPolicy.retentionDays
                                    )
                                }
                            }
                        }
                    )
                )
                .labelsHidden()
                .toggleStyle(.switch)
                .disabled(viewModel.isReadOnly || viewModel.isMutating)
                .help(viewModel.isReadOnly ? readOnlyTip : "")
            }

            HStack(spacing: GuildTokens.Spacing.s3) {
                Stepper(
                    MacL10n.string("mac.admin.diag.retentionField", locale: locale, args: [String(retentionDraft)]),
                    value: $retentionDraft,
                    in: 7...365
                )
                .disabled(viewModel.isReadOnly)

                Button(MacL10n.string("common.save", locale: locale)) {
                    showRetentionConfirm = true
                }
                .disabled(viewModel.isReadOnly || viewModel.isMutating || Int32(retentionDraft) == viewModel.diagnosticsPolicy.retentionDays)
                .help(viewModel.isReadOnly ? readOnlyTip : "")
            }
        }
        .guildCardStyle()
    }

    private var hubLogsExportCard: some View {
        HStack {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                Text(MacL10n.string("mac.admin.diag.logsExportTitle", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Text(MacL10n.string("mac.admin.diag.logsExportDesc", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
                if let export = viewModel.lastHubLogsExport {
                    Text("\(export.filename) · \(export.byteCount) B")
                        .font(.ghMonoSmall)
                        .foregroundStyle(Color.ghStatusSuccess)
                }
            }
            Spacer()
            Button(MacL10n.string("mac.admin.diag.logsExportButton", locale: locale)) {
                Task { _ = await viewModel.exportHubLogs() }
            }
            .disabled(viewModel.isReadOnly || viewModel.isMutating)
            .help(viewModel.isReadOnly ? readOnlyTip : "")
        }
        .guildCardStyle()
    }

    private var clientErrorsCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.admin.diag.clientErrorsTitle", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)

            if viewModel.filteredClientErrors.isEmpty {
                Text(MacL10n.string("admin.diag.empty", locale: locale, args: [String(viewModel.diagnosticsPolicy.retentionDays)]))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            } else {
                ForEach(viewModel.filteredClientErrors) { group in
                    Button {
                        viewModel.selectedClientErrorGroup = group
                    } label: {
                        HStack(spacing: GuildTokens.Spacing.s2) {
                            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                                HStack(spacing: GuildTokens.Spacing.s2) {
                                    Text(group.sample.errorCode.isEmpty ? String(group.stackHash.prefix(12)) : group.sample.errorCode)
                                        .font(.ghLabel)
                                        .foregroundStyle(Color.ghTextPrimary)
                                    GuildStatusBadge("×\(group.count)", tone: .warning)
                                    ForEach(group.platforms, id: \.self) { plat in
                                        GuildStatusBadge(plat, tone: .neutral)
                                    }
                                    ForEach(group.appVersions, id: \.self) { ver in
                                        GuildStatusBadge("v\(ver)", tone: .info)
                                    }
                                }
                                Text(group.sample.firstStackLine)
                                    .font(.ghMonoSmall)
                                    .foregroundStyle(Color.ghTextSecondary)
                                    .lineLimit(1)
                            }
                            Spacer()
                            if group.sample.symbolicated {
                                GuildStatusBadge(MacL10n.string("mac.admin.diag.symbolicated", locale: locale), tone: .success)
                            }
                        }
                        .padding(GuildTokens.Spacing.s3)
                        .background(viewModel.highlightedItemID == group.id ? Color.ghBrandPrimaryTint : Color.ghSurfaceSecondary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                    .buttonStyle(.plain)
                }
            }
        }
        .guildCardStyle()
    }
}
