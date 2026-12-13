// GuildHallMacCore — P19 Tab 3 (On-duty), Tab 4 (Handovers), and Tab 5 (Policies) SwiftUI views (WP-184, WP-198).

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

// MARK: - Tab 3: On-duty (值班)

public struct AdminPeopleOnDutyTabView: View {
    @Bindable public var viewModel: AdminPeopleViewModel
    public let locale: GuildLocale
    @State private var isCreatingRoster: Bool = false

    public init(viewModel: AdminPeopleViewModel, locale: GuildLocale) {
        self.viewModel = viewModel
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            // Routing summary card (exact WP-184 text)
            HStack(alignment: .top, spacing: GuildTokens.Spacing.s3) {
                GuildIcon.onDuty.swiftUIImage
                    .font(.ghTitle)
                    .foregroundStyle(Color.ghBrandPrimary)
                Text(viewModel.routingSummaryText(locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
            }
            .guildCardStyle()

            if viewModel.onDutyRoster == nil && !viewModel.onDutyNow.rosterConfigured && !isCreatingRoster {
                VStack(spacing: GuildTokens.Spacing.s3) {
                    GuildEmptyStateView(
                        icon: .onDuty,
                        title: MacL10n.string("admin.p19.tab.onduty", locale: locale),
                        detail: MacL10n.string("onduty.empty", locale: locale)
                    )
                    if viewModel.isAdmin {
                        Button(MacL10n.string("mac.p19.onduty.createRoster", locale: locale)) {
                            isCreatingRoster = true
                        }
                    }
                }
                .guildCardStyle()
            } else {
                nowOnDutyCard
                rosterEditorCard
            }
        }
    }

    private var nowOnDutyCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                Text(MacL10n.string("mac.p19.onduty.nowCardTitle", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                Button(MacL10n.string("mac.p19.onduty.sendTestAlert", locale: locale)) {
                    Task { _ = await viewModel.sendOnDutyTestAlert(locale: locale) }
                }
                .disabled(!viewModel.isAdmin || viewModel.isMutating)
                .help(viewModel.isAdmin ? "" : viewModel.readOnlyTooltip(locale: locale))
            }

            HStack(spacing: GuildTokens.Spacing.s4) {
                onDutyPersonTile(
                    roleLabel: MacL10n.string("admin.onduty.primary", locale: locale),
                    person: viewModel.onDutyNow.primary,
                    tone: .info
                )
                if viewModel.isAdmin {
                    onDutyPersonTile(
                        roleLabel: MacL10n.string("admin.onduty.backup", locale: locale),
                        person: viewModel.onDutyNow.backup,
                        tone: .neutral
                    )
                }
            }
        }
        .guildCardStyle()
    }

    private func onDutyPersonTile(roleLabel: String, person: OnDutyPersonState?, tone: GuildBadgeTone) -> some View {
        HStack(spacing: GuildTokens.Spacing.s3) {
            let initials = person.map { String($0.name.prefix(2)).uppercased() } ?? "—"
            Text(initials)
                .font(.ghLabel)
                .foregroundStyle(tone.foreground)
                .frame(width: 36, height: 36)
                .background(tone.background)
                .clipShape(Circle())
                .overlay(Circle().strokeBorder(tone.border, lineWidth: 1))

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                Text(roleLabel)
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
                if let person, !person.name.isEmpty {
                    Text(person.name)
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghTextPrimary)
                    let untilStr = GuildL10n.formatShortDate(unixMs: person.until, locale: locale)
                    Text(MacL10n.string("mac.p19.onduty.until", locale: locale, args: [untilStr]))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                } else {
                    Text(MacL10n.string("mac.p19.onduty.unassigned", locale: locale))
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextMuted)
                }
            }
            Spacer()
        }
        .padding(GuildTokens.Spacing.s3)
        .background(Color.ghSurfaceSecondary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
    }

    private var rosterEditorCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.p19.onduty.editorTitle", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)

            if !viewModel.onDutyFieldErrors.isEmpty {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    ForEach(viewModel.onDutyFieldErrors) { fieldErr in
                        HStack(spacing: GuildTokens.Spacing.s2) {
                            GuildIcon.alertCritical.swiftUIImage
                                .foregroundStyle(Color.ghStatusCritical)
                            Text("\(fieldErr.field): \(fieldErr.message)")
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghStatusCritical)
                        }
                    }
                }
                .padding(GuildTokens.Spacing.s3)
                .background(Color.ghStatusCriticalTint)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            }

            HStack(spacing: GuildTokens.Spacing.s3) {
                TextField(
                    MacL10n.string("mac.p19.onduty.rosterName", locale: locale),
                    text: $viewModel.onDutyDraft.name
                )
                .textFieldStyle(.roundedBorder)
                .disabled(!viewModel.isAdmin)

                TextField(
                    MacL10n.string("mac.p19.onduty.timezone", locale: locale),
                    text: $viewModel.onDutyDraft.timezone
                )
                .textFieldStyle(.roundedBorder)
                .frame(maxWidth: 180)
                .disabled(!viewModel.isAdmin)

                TextField(
                    MacL10n.string("mac.p19.onduty.handoffTime", locale: locale),
                    text: $viewModel.onDutyDraft.handoffTime
                )
                .textFieldStyle(.roundedBorder)
                .frame(maxWidth: 120)
                .disabled(!viewModel.isAdmin)
            }

            Picker(
                MacL10n.string("mac.p19.onduty.rotation", locale: locale),
                selection: $viewModel.onDutyDraft.rotation
            ) {
                Text(MacL10n.string("mac.p19.onduty.rotation.weekly", locale: locale))
                    .tag(Guildhall_V1_OnDutyRotation.weekly)
                Text(MacL10n.string("mac.p19.onduty.rotation.custom", locale: locale))
                    .tag(Guildhall_V1_OnDutyRotation.custom)
            }
            .pickerStyle(.segmented)
            .frame(maxWidth: 320)
            .disabled(!viewModel.isAdmin)

            if viewModel.onDutyDraft.rotation == .weekly {
                weeklyRotationEditor
            } else {
                customSlotsEditor
            }

            HStack {
                Spacer()
                Button(MacL10n.string("common.save", locale: locale)) {
                    Task { _ = await viewModel.saveOnDutyRoster(locale: locale) }
                }
                .disabled(!viewModel.isAdmin || viewModel.isMutating)
                .help(viewModel.isAdmin ? "" : viewModel.readOnlyTooltip(locale: locale))
            }
        }
        .guildCardStyle()
    }

    private var weeklyRotationEditor: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            TextField(
                MacL10n.string("mac.p19.onduty.weeklyStartDate", locale: locale),
                text: $viewModel.onDutyDraft.weeklyStartDate
            )
            .textFieldStyle(.roundedBorder)
            .frame(maxWidth: 220)
            .disabled(!viewModel.isAdmin)

            Text(MacL10n.string("mac.p19.onduty.weeklyPrimaryOrder", locale: locale))
                .font(.ghLabel)
                .foregroundStyle(Color.ghTextPrimary)

            HStack(spacing: GuildTokens.Spacing.s2) {
                ForEach(viewModel.onDutyDraft.weeklyPrimaryMemberIDs, id: \.self) { mid in
                    let name = viewModel.members.first(where: { $0.id == mid })?.name ?? mid
                    GuildStatusBadge(name, tone: .info)
                }
            }

            Text(MacL10n.string("mac.p19.onduty.weeklyBackupOrder", locale: locale))
                .font(.ghLabel)
                .foregroundStyle(Color.ghTextPrimary)

            HStack(spacing: GuildTokens.Spacing.s2) {
                ForEach(viewModel.onDutyDraft.weeklyBackupMemberIDs, id: \.self) { mid in
                    let name = viewModel.members.first(where: { $0.id == mid })?.name ?? mid
                    GuildStatusBadge(name, tone: .neutral)
                }
            }
        }
    }

    private var customSlotsEditor: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack {
                Text(MacL10n.string("mac.p19.onduty.customSlots", locale: locale))
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                Button(MacL10n.string("mac.p19.onduty.addSlot", locale: locale)) {
                    let nowMs = viewModel.appStore.clock.nowMs()
                    let firstAdmin = viewModel.eligibleOnDutyAdmins.first
                    viewModel.onDutySlotsDraft.append(
                        OnDutySlotItem(
                            memberID: firstAdmin?.id ?? viewModel.currentMemberID,
                            memberName: firstAdmin?.name ?? "Admin",
                            kind: .primary,
                            startsAtMs: nowMs,
                            endsAtMs: nowMs + 7 * 86_400_000
                        )
                    )
                }
                .disabled(!viewModel.isAdmin)
            }

            ForEach(Array(viewModel.onDutySlotsDraft.enumerated()), id: \.element.id) { idx, slot in
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildStatusBadge(
                        MacL10n.string(slot.kind == .primary ? "admin.onduty.primary" : "admin.onduty.backup", locale: locale),
                        tone: slot.kind == .primary ? .info : .neutral
                    )
                    Text(slot.memberName)
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextPrimary)
                    Text("\(GuildL10n.formatShortDate(unixMs: slot.startsAtMs, locale: locale)) → \(GuildL10n.formatShortDate(unixMs: slot.endsAtMs, locale: locale))")
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                    Spacer()
                    if viewModel.isAdmin {
                        Button(MacL10n.string("common.delete", locale: locale), role: .destructive) {
                            viewModel.onDutySlotsDraft.remove(at: idx)
                        }
                    }
                }
                .padding(GuildTokens.Spacing.s2)
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            }
        }
    }
}

// MARK: - Tab 4: Handovers (交接)

public struct AdminPeopleHandoversTabView: View {
    @Bindable public var viewModel: AdminPeopleViewModel
    public let locale: GuildLocale

    public init(viewModel: AdminPeopleViewModel, locale: GuildLocale) {
        self.viewModel = viewModel
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            if viewModel.handovers.isEmpty {
                GuildEmptyStateView(
                    icon: .handover,
                    title: MacL10n.string("admin.p19.tab.handovers", locale: locale),
                    detail: MacL10n.string("handovers.empty", locale: locale)
                )
                .guildCardStyle()
            } else {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    Picker("", selection: $viewModel.handoverFilter) {
                        Text(MacL10n.string("mac.p19.handovers.filter.all", locale: locale)).tag(HandoverFilterMode.all)
                        Text(MacL10n.string("mac.p19.handovers.filter.open", locale: locale)).tag(HandoverFilterMode.open)
                        Text(MacL10n.string("mac.p19.handovers.filter.completed", locale: locale)).tag(HandoverFilterMode.completed)
                    }
                    .pickerStyle(.segmented)
                    .frame(maxWidth: 300)
                    Spacer()
                }

                HStack(alignment: .top, spacing: GuildTokens.Spacing.s4) {
                    // Left: handover list
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        Text(MacL10n.string("mac.p19.handovers.listTitle", locale: locale))
                            .font(.ghHeadline)
                            .foregroundStyle(Color.ghTextPrimary)

                        ForEach(viewModel.filteredHandovers) { handover in
                            let isSelected = viewModel.selectedHandover?.id == handover.id
                            Button {
                                viewModel.selectedHandoverID = handover.id
                            } label: {
                                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                                    HStack {
                                        Text(handover.member.name)
                                            .font(.ghLabel)
                                            .foregroundStyle(Color.ghTextPrimary)
                                        Spacer()
                                        GuildStatusBadge(
                                            handover.progressText(locale: locale),
                                            tone: handover.isCompleted ? .success : .warning
                                        )
                                    }
                                    HStack(spacing: GuildTokens.Spacing.s2) {
                                        Text(reasonLabel(handover.reason))
                                            .font(.ghCaption)
                                            .foregroundStyle(Color.ghTextSecondary)
                                        Text(GuildL10n.formatShortDate(unixMs: handover.startedAtMs, locale: locale))
                                            .font(.ghCaption)
                                            .foregroundStyle(Color.ghTextMuted)
                                    }
                                }
                                .padding(GuildTokens.Spacing.s3)
                                .background(isSelected ? Color.ghBrandPrimaryTint : Color.ghSurfaceSecondary)
                                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                            }
                            .buttonStyle(.plain)
                        }
                    }
                    .frame(minWidth: 260, maxWidth: 300)
                    .guildCardStyle()

                    // Right: handover detail
                    if let active = viewModel.selectedHandover {
                        handoverDetailCard(active)
                    }
                }
            }
        }
    }

    private func handoverDetailCard(_ handover: HandoverChecklist) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(handover.member.name)
                        .font(.ghTitle)
                        .foregroundStyle(Color.ghTextPrimary)
                    Text("\(reasonLabel(handover.reason)) · \(handover.progressText(locale: locale))")
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                }
                Spacer()
                if handover.isCompleted {
                    GuildStatusBadge(MacL10n.string("mac.p19.handovers.completedReadOnly", locale: locale), tone: .success)
                }
            }

            ForEach(handover.items) { item in
                handoverItemRow(item, in: handover)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .guildCardStyle()
    }

    private func handoverItemRow(_ item: HandoverChecklistItem, in handover: HandoverChecklist) -> some View {
        let isActionable = !handover.isCompleted && item.state == .todo && viewModel.isAdmin
        let eligible = viewModel.eligibleReassignMembers(for: item, in: handover)
        let neededRoleName = MacL10n.string(WP180PermissionCatalog.roleTitleKey(item.neededRoleRequirement), locale: locale)

        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildStatusBadge(MacL10n.string(item.kindKey, locale: locale), tone: .info)
                Text(item.ref)
                    .font(.ghMonoSmall)
                    .foregroundStyle(Color.ghTextSecondary)
                Spacer()
                GuildStatusBadge(itemStateLabel(item.state), tone: itemStateTone(item.state))
            }

            Text(item.summary)
                .font(.ghLabel)
                .foregroundStyle(Color.ghTextPrimary)

            Text(MacL10n.string("mac.p19.handovers.suggestedAction", locale: locale, args: [item.suggestedActionText(locale: locale)]))
                .font(.ghCaption)
                .foregroundStyle(Color.ghTextSecondary)

            if item.kind == .devinfoRecipient && viewModel.canViewSigningTab {
                Button(MacL10n.string("mac.p19.handovers.openRemoveRMWizard", locale: locale)) {
                    Task { await viewModel.openRemoveReleaseManagerWizard(for: handover.member.memberID) }
                }
            }

            if isActionable {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    if eligible.isEmpty {
                        Text(MacL10n.string("mac.p19.handovers.noEligibleMembers", locale: locale))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextMuted)
                    } else {
                        let selectionBinding = Binding<String>(
                            get: { viewModel.reassignSelectionByItemID[item.id] ?? item.suggestedTo?.memberID ?? eligible.first?.id ?? "" },
                            set: { viewModel.reassignSelectionByItemID[item.id] = $0 }
                        )
                        Picker(MacL10n.string("mac.p19.handovers.neededRole", locale: locale, args: [neededRoleName]), selection: selectionBinding) {
                            ForEach(eligible) { m in
                                Text(m.name).tag(m.id)
                            }
                        }
                        .frame(maxWidth: 220)

                        Button(MacL10n.string("admin.handover.reassign", locale: locale)) {
                            let target = selectionBinding.wrappedValue
                            Task { await viewModel.reassignHandoverItem(item, toMemberID: target) }
                        }
                        .disabled(viewModel.isMutating)
                    }

                    Button(MacL10n.string("admin.handover.close", locale: locale)) {
                        Task { await viewModel.closeHandoverItem(item) }
                    }
                    .disabled(viewModel.isMutating)
                }

                // Waive: super_admin ONLY + required note
                if viewModel.isSuperAdmin {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        let noteBinding = Binding<String>(
                            get: { viewModel.waiveNoteByItemID[item.id] ?? "" },
                            set: { viewModel.waiveNoteByItemID[item.id] = $0 }
                        )
                        TextField(
                            MacL10n.string("mac.p19.handovers.waiveNotePlaceholder", locale: locale),
                            text: noteBinding
                        )
                        .textFieldStyle(.roundedBorder)

                        Button(MacL10n.string("admin.handover.waive", locale: locale)) {
                            Task { _ = await viewModel.waiveHandoverItem(item, note: noteBinding.wrappedValue, locale: locale) }
                        }
                        .disabled(noteBinding.wrappedValue.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty || viewModel.isMutating)
                    }
                } else {
                    Text(MacL10n.string("mac.p19.handovers.waiveSuperAdminOnly", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextMuted)
                }
            } else if !item.note.isEmpty {
                Text(item.note)
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
            }
        }
        .padding(GuildTokens.Spacing.s3)
        .background(Color.ghSurfaceSecondary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
    }

    private func reasonLabel(_ reason: Guildhall_V1_HandoverReason) -> String {
        switch reason {
        case .deactivation: return MacL10n.string("mac.p19.handovers.reason.deactivation", locale: locale)
        case .roleRemoved: return MacL10n.string("mac.p19.handovers.reason.roleRemoved", locale: locale)
        default: return MacL10n.string("mac.p19.handovers.reason.manual", locale: locale)
        }
    }

    private func itemStateLabel(_ state: Guildhall_V1_HandoverItemState) -> String {
        switch state {
        case .reassigned: return MacL10n.string("mac.p19.handovers.itemState.reassigned", locale: locale)
        case .closed: return MacL10n.string("mac.p19.handovers.itemState.closed", locale: locale)
        case .waived: return MacL10n.string("mac.p19.handovers.itemState.waived", locale: locale)
        default: return MacL10n.string("mac.p19.handovers.itemState.todo", locale: locale)
        }
    }

    private func itemStateTone(_ state: Guildhall_V1_HandoverItemState) -> GuildBadgeTone {
        switch state {
        case .reassigned, .closed: return .success
        case .waived: return .info
        default: return .warning
        }
    }
}

// MARK: - Tab 5: Policies (策略)

public struct AdminPeoplePoliciesTabView: View {
    @Bindable public var viewModel: AdminPeopleViewModel
    public let locale: GuildLocale

    public init(viewModel: AdminPeopleViewModel, locale: GuildLocale) {
        self.viewModel = viewModel
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            if viewModel.isTabEmpty(.policies) {
                GuildEmptyStateView(
                    icon: .privacy,
                    title: MacL10n.string("admin.p19.tab.policies", locale: locale),
                    detail: MacL10n.string("mac.p19.policies.empty", locale: locale)
                )
                .guildCardStyle()
            } else {
                switchesAndRetentionCard
                automationPoliciesCard
                privacyNoticeVersionsCard
                twoPersonActionsCard
                policyYAMLCard
            }
        }
        .sheet(isPresented: $viewModel.isPublishNoticePresented) {
            publishNoticeSheet
        }
    }

    private var switchesAndRetentionCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            // WP-198: Merge queued messages from the same sender (default off)
            HStack(alignment: .top) {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string("mac.p19.policies.mergeQueued.title", locale: locale))
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghTextPrimary)
                    Text(MacL10n.string("mac.p19.policies.mergeQueued.help", locale: locale))
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextSecondary)
                }
                Spacer()
                Toggle(
                    "",
                    isOn: Binding(
                        get: { viewModel.policies.mergeQueuedSameSender },
                        set: { viewModel.requestToggleMergeQueued($0, locale: locale) }
                    )
                )
                .labelsHidden()
                .toggleStyle(.switch)
                .disabled(!viewModel.isAdmin || viewModel.isMutating)
            }

            Divider()

            // Q17: Active-time tracking (default on)
            HStack(alignment: .top) {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string("mac.p19.policies.activeTime.title", locale: locale))
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghTextPrimary)
                    Text(MacL10n.string("mac.p19.policies.activeTime.help", locale: locale))
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextSecondary)
                }
                Spacer()
                Toggle(
                    "",
                    isOn: Binding(
                        get: { viewModel.policies.activeTimeEnabled },
                        set: { viewModel.requestToggleActiveTime($0, locale: locale) }
                    )
                )
                .labelsHidden()
                .toggleStyle(.switch)
                .disabled(!viewModel.isAdmin || viewModel.isMutating)
            }

            Divider()

            // Prompt text retention (default 180, range 30..3650)
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                Text(MacL10n.string("mac.p19.policies.promptRetention.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Text(MacL10n.string("mac.p19.policies.promptRetention.help", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
                HStack(spacing: GuildTokens.Spacing.s2) {
                    TextField("180", text: $viewModel.promptRetentionInput)
                        .textFieldStyle(.roundedBorder)
                        .frame(maxWidth: 120)
                        .disabled(!viewModel.isAdmin)
                    Button(MacL10n.string("common.save", locale: locale)) {
                        viewModel.requestSavePromptRetention(locale: locale)
                    }
                    .disabled(!viewModel.isAdmin || viewModel.isMutating)
                }
                if let err = viewModel.promptRetentionError {
                    Text(err)
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghStatusCritical)
                }
            }
        }
        .guildCardStyle()
    }

    private var automationPoliciesCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.p19.policies.automation.title", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)
            Text(MacL10n.string("mac.p19.policies.automation.subtitle", locale: locale))
                .font(.ghCaption)
                .foregroundStyle(Color.ghTextSecondary)

            ForEach(viewModel.policies.automationPolicies) { row in
                AutomationPolicyRowEditor(row: row, viewModel: viewModel, locale: locale)
            }
        }
        .guildCardStyle()
        .accessibilityIdentifier("p19.policies.automationCard")
    }

    private var privacyNoticeVersionsCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                Text(MacL10n.string("mac.p19.policies.privacyVersions.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                Button(MacL10n.string("mac.p19.policies.privacyVersions.publishNew", locale: locale)) {
                    if let latest = viewModel.policies.privacyNoticeVersions.first {
                        viewModel.publishNoticeEN = latest.textEN
                        viewModel.publishNoticeZH = latest.textZH
                    }
                    viewModel.publishNoticeError = nil
                    viewModel.isPublishNoticePresented = true
                }
                .disabled(!viewModel.isAdmin || viewModel.isMutating)
            }

            ForEach(viewModel.policies.privacyNoticeVersions) { ver in
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    HStack {
                        GuildStatusBadge("v\(ver.version)", tone: .info)
                        Text("\(ver.publishedByName) · \(EffectivePermissionRow.formatISODate(ver.publishedAtMs))")
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                        Spacer()
                        Text("\(ver.ackedCount) / \(ver.totalMembersCount)")
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                    }
                    Text(locale == .zhHans ? ver.textZH : ver.textEN)
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextPrimary)
                        .lineLimit(3)
                }
                .padding(GuildTokens.Spacing.s3)
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            }
        }
        .guildCardStyle()
    }

    private var twoPersonActionsCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            Text(MacL10n.string("mac.p19.policies.twoPerson.title", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)
            Text(MacL10n.string("mac.p19.policies.twoPerson.subtitle", locale: locale))
                .font(.ghCaption)
                .foregroundStyle(Color.ghTextSecondary)

            ForEach(TwoPersonActionPolicySpec.compiledCatalog) { spec in
                HStack(spacing: GuildTokens.Spacing.s3) {
                    Text(locale == .zhHans ? spec.titleZH : spec.titleEN)
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextPrimary)
                    Spacer()
                    GuildStatusBadge(locale == .zhHans ? spec.initiatorZH : spec.initiatorEN, tone: .neutral)
                    Text("→")
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextMuted)
                    GuildStatusBadge(locale == .zhHans ? spec.secondPersonZH : spec.secondPersonEN, tone: .info)
                }
                .padding(.horizontal, GuildTokens.Spacing.s3)
                .padding(.vertical, GuildTokens.Spacing.s2)
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
            }
        }
        .guildCardStyle()
    }

    private var policyYAMLCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                Text(MacL10n.string("mac.p19.policies.yaml.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                if !viewModel.isSuperAdmin {
                    GuildStatusBadge(MacL10n.string("admin.roles.onlySuper", locale: locale), tone: .neutral)
                }
            }

            if !viewModel.isSuperAdmin {
                Text(MacL10n.string("mac.p19.policies.yaml.superAdminOnly", locale: locale))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
            }

            TextEditor(text: $viewModel.policyYAMLDraft)
                .font(.ghMonoSmall)
                .frame(minHeight: 140)
                .disabled(!viewModel.isSuperAdmin)
                .padding(GuildTokens.Spacing.s2)
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))

            HStack {
                Spacer()
                Button(MacL10n.string("common.save", locale: locale)) {
                    viewModel.requestSavePolicyYAML(locale: locale)
                }
                .disabled(!viewModel.isSuperAdmin || viewModel.isMutating)
            }
        }
        .guildCardStyle()
    }

    private var publishNoticeSheet: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.p19.policies.privacyVersions.publishNew", locale: locale))
                .font(.ghTitle)
                .foregroundStyle(Color.ghTextPrimary)

            Text(MacL10n.string("mac.p19.policies.privacyVersions.englishText", locale: locale))
                .font(.ghLabel)
            TextEditor(text: $viewModel.publishNoticeEN)
                .font(.ghBodyCompact)
                .frame(minHeight: 90)
                .padding(GuildTokens.Spacing.s2)
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))

            Text(MacL10n.string("mac.p19.policies.privacyVersions.chineseText", locale: locale))
                .font(.ghLabel)
            TextEditor(text: $viewModel.publishNoticeZH)
                .font(.ghBodyCompact)
                .frame(minHeight: 90)
                .padding(GuildTokens.Spacing.s2)
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))

            if let err = viewModel.publishNoticeError {
                Text(err)
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghStatusCritical)
            }

            HStack {
                Spacer()
                Button(MacL10n.string("common.cancel", locale: locale)) {
                    viewModel.isPublishNoticePresented = false
                }
                Button(MacL10n.string("mac.p19.policies.privacyVersions.publishNew", locale: locale)) {
                    Task { _ = await viewModel.submitPublishPrivacyNotice(locale: locale) }
                }
                .disabled(viewModel.isMutating)
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .frame(minWidth: 540)
        .background(Color.ghSurfacePrimary)
    }
}

/// Interactive row in P19 › Policies for editing per-project Phase 3 automation autonomy (L0–L2),
/// approver role, and kill-switch scope with mandatory audited confirmation (`policy.updated`).
private struct AutomationPolicyRowEditor: View {
    let row: AutomationProjectPolicyRow
    @Bindable var viewModel: AdminPeopleViewModel
    let locale: GuildLocale

    @State private var maxAutonomy: AutomationAutonomyLevel
    @State private var approverRole: String
    @State private var killSwitchScope: String

    init(row: AutomationProjectPolicyRow, viewModel: AdminPeopleViewModel, locale: GuildLocale) {
        self.row = row
        self.viewModel = viewModel
        self.locale = locale
        self._maxAutonomy = State(initialValue: row.maxAutonomyLevel)
        self._approverRole = State(initialValue: row.approverRole)
        self._killSwitchScope = State(initialValue: row.killSwitchScope)
    }

    private var isDirty: Bool {
        maxAutonomy != row.maxAutonomyLevel
            || approverRole != row.approverRole
            || killSwitchScope != row.killSwitchScope
    }

    var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack {
                Text(row.projectName)
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghTextPrimary)
                GuildStatusBadge(row.projectID, tone: .neutral)
                GuildStatusBadge("v\(row.version)", tone: .info)
                Spacer()
                Button(MacL10n.string("common.save", locale: locale)) {
                    viewModel.requestSaveAutomationPolicy(
                        projectID: row.projectID,
                        maxAutonomyLevel: maxAutonomy,
                        approverRole: approverRole,
                        killSwitchScope: killSwitchScope,
                        locale: locale
                    )
                }
                .disabled(!viewModel.isAdmin || viewModel.isMutating || !isDirty)
                .accessibilityIdentifier("p19.policies.automation.save.\(row.projectID)")
            }

            HStack(spacing: GuildTokens.Spacing.s3) {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string("mac.p19.policies.automation.maxAutonomy", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                    Picker("", selection: $maxAutonomy) {
                        ForEach(AutomationAutonomyLevel.allCases) { lvl in
                            Text(lvl.rawValue).tag(lvl)
                        }
                    }
                    .pickerStyle(.segmented)
                    .frame(width: 150)
                    .disabled(!viewModel.isAdmin)
                }

                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string("mac.p19.policies.automation.approver", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                    Picker("", selection: $approverRole) {
                        Text(MacL10n.string("mac.p19.policies.automation.approver.lead", locale: locale)).tag("lead")
                        Text(MacL10n.string("mac.p19.policies.automation.approver.deptLead", locale: locale)).tag("dept_lead")
                        Text(MacL10n.string("mac.p19.policies.automation.approver.admin", locale: locale)).tag("admin")
                    }
                    .frame(width: 170)
                    .disabled(!viewModel.isAdmin)
                }

                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string("mac.p19.policies.automation.killSwitchScope", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                    Picker("", selection: $killSwitchScope) {
                        Text(MacL10n.string("mac.p19.policies.automation.scope.project", locale: locale)).tag("project")
                        Text(MacL10n.string("mac.p19.policies.automation.scope.automationsOnly", locale: locale)).tag("automations_only")
                        Text(MacL10n.string("mac.p19.policies.automation.scope.all", locale: locale)).tag("all")
                    }
                    .frame(width: 180)
                    .disabled(!viewModel.isAdmin)
                }
                Spacer()
            }
        }
        .padding(GuildTokens.Spacing.s3)
        .background(Color.ghSurfaceSecondary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
        .onChange(of: row) { _, next in
            maxAutonomy = next.maxAutonomyLevel
            approverRole = next.approverRole
            killSwitchScope = next.killSwitchScope
        }
    }
}
