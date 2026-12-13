// GuildHallMacCore — P19 Tab 1 (Members) and Tab 2 (Roles + "Who can do what") SwiftUI views (WP-184).

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI
#if canImport(AppKit)
import AppKit
#endif

// MARK: - Tab 1: Members (成员)

public struct AdminPeopleMembersTabView: View {
    @Bindable public var viewModel: AdminPeopleViewModel
    public let locale: GuildLocale

    public init(viewModel: AdminPeopleViewModel, locale: GuildLocale) {
        self.viewModel = viewModel
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            filterToolbar

            if viewModel.visibleMembers.isEmpty {
                GuildEmptyStateView(
                    icon: .roles,
                    title: MacL10n.string("admin.p19.tab.members", locale: locale),
                    detail: MacL10n.string("members.empty", locale: locale)
                )
                .guildCardStyle()
            } else {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    ForEach(viewModel.visibleMembers) { member in
                        memberRowCard(member)
                    }
                }
                .guildCardStyle()
            }
        }
        .sheet(isPresented: $viewModel.isAddMemberPresented) {
            addMemberSheet
        }
        .sheet(item: $viewModel.editingMember) { member in
            editMemberSheet(member)
        }
        .sheet(item: $viewModel.deactivatingMember) { member in
            deactivateMemberSheet(member)
        }
    }

    private var filterToolbar: some View {
        HStack(spacing: GuildTokens.Spacing.s2) {
            TextField(
                MacL10n.string("mac.p19.members.searchPlaceholder", locale: locale),
                text: $viewModel.memberSearchQuery
            )
            .textFieldStyle(.roundedBorder)

            Picker("", selection: $viewModel.memberStatusFilter) {
                Text(MacL10n.string("mac.p19.members.filter.allStatuses", locale: locale)).tag("")
                Text(MacL10n.string("member.status.invited", locale: locale)).tag(Guildhall_V1_MemberStatus.invited.protoEnumName)
                Text(MacL10n.string("member.status.active", locale: locale)).tag(Guildhall_V1_MemberStatus.active.protoEnumName)
                Text(MacL10n.string("member.status.deactivated", locale: locale)).tag(Guildhall_V1_MemberStatus.deactivated.protoEnumName)
            }
            .frame(maxWidth: 140)

            Picker("", selection: $viewModel.memberRoleFilter) {
                Text(MacL10n.string("mac.p19.members.filter.allRoles", locale: locale)).tag("")
                ForEach([
                    Guildhall_V1_Role.superAdmin, .admin, .executive, .releaseManager,
                    .deptLead, .lead, .developer, .builder, .member,
                ], id: \.rawValue) { r in
                    Text(MacL10n.string(WP180PermissionCatalog.roleTitleKey(r), locale: locale))
                        .tag(r.protoEnumName)
                }
            }
            .frame(maxWidth: 160)

            Picker("", selection: $viewModel.memberDepartmentFilter) {
                Text(MacL10n.string("mac.p19.members.filter.allDepartments", locale: locale)).tag("")
                ForEach(viewModel.availableDepartments, id: \.self) { dept in
                    Text(dept).tag(dept)
                }
            }
            .frame(maxWidth: 150)

            Spacer()

            Button(MacL10n.string("mac.p19.members.addMember", locale: locale)) {
                viewModel.isAddMemberPresented = true
                Task { await viewModel.searchFeishuCandidates() }
            }
            .disabled(!viewModel.isAdmin || viewModel.isMutating)
            .help(viewModel.isAdmin ? "" : viewModel.readOnlyTooltip(locale: locale))
        }
        .guildCardStyle()
    }

    private func memberRowCard(_ member: MemberRecord) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack(alignment: .center, spacing: GuildTokens.Spacing.s2) {
                Text(member.name)
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)

                if member.isOwner {
                    GuildStatusBadge(MacL10n.string("role.owner", locale: locale), tone: .ai)
                }

                GuildStatusBadge(
                    MacL10n.string(viewModel.memberStatusLabelKey(member.status), locale: locale),
                    tone: viewModel.memberStatusTone(member.status)
                )

                Text(member.feishuOpenID)
                    .font(.ghMonoSmall)
                    .foregroundStyle(Color.ghTextSecondary)

                Spacer()

                if !member.departmentName.isEmpty {
                    GuildStatusBadge(member.departmentName, tone: .neutral)
                }

                let lastSeen = member.lastSignInAt.map { GuildL10n.formatShortDate(unixMs: $0, locale: locale) }
                    ?? MacL10n.string("mac.p19.members.lastSeenNever", locale: locale)
                Text(lastSeen)
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)

                Menu("•••") {
                    Button(MacL10n.string("mac.p19.members.action.edit", locale: locale)) {
                        viewModel.beginEditMember(member)
                    }
                    .disabled(!viewModel.isAdmin)

                    if member.status == Guildhall_V1_MemberStatus.deactivated.protoEnumName {
                        Button(MacL10n.string("mac.p19.members.action.reactivate", locale: locale)) {
                            Task { await viewModel.reactivateMember(member) }
                        }
                        .disabled(!viewModel.isAdmin)
                    } else {
                        Button(MacL10n.string("mac.p19.members.action.deactivate", locale: locale), role: .destructive) {
                            viewModel.beginDeactivateMember(member)
                        }
                        .disabled(!viewModel.canDeactivateMember(member))
                    }

                    Button(MacL10n.string("mac.p19.members.action.startHandover", locale: locale)) {
                        Task { await viewModel.startHandoverForMember(member) }
                    }
                    .disabled(!viewModel.isAdmin)

                    Divider()

                    Button(MacL10n.string("mac.p19.members.action.effectivePermissions", locale: locale)) {
                        Task { await viewModel.openEffectivePermissions(for: member) }
                    }
                }
                .menuStyle(.borderlessButton)
                .fixedSize()
            }

            HStack(spacing: GuildTokens.Spacing.s2) {
                ForEach(member.roles, id: \.grantID) { grant in
                    AdminRoleChipView(roleName: grant.role, scope: grant.scope, locale: locale)
                }
                if !member.projectIDs.isEmpty {
                    Text("\(MacL10n.string("mac.p19.members.col.projects", locale: locale)): \(member.projectIDs.joined(separator: ", "))")
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                }
            }
        }
        .padding(GuildTokens.Spacing.s3)
        .background(Color.ghSurfaceSecondary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
    }

    private var addMemberSheet: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            Text(MacL10n.string("mac.p19.members.addDialog.title", locale: locale))
                .font(.ghTitle)
                .foregroundStyle(Color.ghTextPrimary)

            HStack(spacing: GuildTokens.Spacing.s2) {
                TextField(
                    MacL10n.string("mac.p19.members.addDialog.feishuSearch", locale: locale),
                    text: $viewModel.addMemberFeishuQuery
                )
                .textFieldStyle(.roundedBorder)
                Button(MacL10n.string("mac.p19.members.addDialog.searchButton", locale: locale)) {
                    Task { await viewModel.searchFeishuCandidates() }
                }
            }

            if viewModel.feishuCandidates.isEmpty {
                Text(MacL10n.string("mac.p19.members.addDialog.noCandidates", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            } else {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    ForEach(viewModel.feishuCandidates) { cand in
                        let selected = viewModel.selectedFeishuCandidate?.openID == cand.openID
                        Button {
                            viewModel.selectedFeishuCandidate = cand
                            viewModel.addMemberDepartmentID = cand.departmentID
                        } label: {
                            HStack {
                                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                                    Text(cand.name)
                                        .font(.ghLabel)
                                        .foregroundStyle(Color.ghTextPrimary)
                                    Text("\(cand.email) · \(cand.departmentName)")
                                        .font(.ghCaption)
                                        .foregroundStyle(Color.ghTextSecondary)
                                }
                                Spacer()
                                if selected {
                                    GuildIcon.checkCircle.swiftUIImage
                                        .foregroundStyle(Color.ghBrandPrimary)
                                }
                            }
                            .padding(GuildTokens.Spacing.s2)
                            .background(selected ? Color.ghBrandPrimaryTint : Color.ghSurfaceSecondary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                        }
                        .buttonStyle(.plain)
                    }
                }
            }

            // Default roles strictly limited to actorGrantableRoles!
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                Text(MacL10n.string("mac.p19.members.addDialog.defaultRoles", locale: locale))
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghTextPrimary)
                ForEach(viewModel.actorGrantableRoles, id: \.rawValue) { role in
                    Toggle(
                        MacL10n.string(WP180PermissionCatalog.roleTitleKey(role), locale: locale),
                        isOn: Binding(
                            get: { viewModel.addMemberSelectedRoles.contains(role) },
                            set: { on in
                                if on { viewModel.addMemberSelectedRoles.insert(role) }
                                else { viewModel.addMemberSelectedRoles.remove(role) }
                            }
                        )
                    )
                }
            }

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                Text(MacL10n.string("mac.p19.members.addDialog.projects", locale: locale))
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghTextPrimary)
                HStack(spacing: GuildTokens.Spacing.s2) {
                    ForEach(viewModel.appStore.projectStore.projects) { proj in
                        Toggle(
                            proj.name,
                            isOn: Binding(
                                get: { viewModel.addMemberSelectedProjects.contains(proj.id) },
                                set: { on in
                                    if on { viewModel.addMemberSelectedProjects.insert(proj.id) }
                                    else { viewModel.addMemberSelectedProjects.remove(proj.id) }
                                }
                            )
                        )
                    }
                }
            }

            TextField(
                MacL10n.string("mac.p19.members.addDialog.department", locale: locale),
                text: $viewModel.addMemberDepartmentID
            )
            .textFieldStyle(.roundedBorder)

            Toggle(
                MacL10n.string("mac.p19.members.addDialog.sendInvite", locale: locale),
                isOn: $viewModel.addMemberSendInvite
            )

            HStack {
                Spacer()
                Button(MacL10n.string("common.cancel", locale: locale)) {
                    viewModel.isAddMemberPresented = false
                }
                Button(MacL10n.string("mac.p19.members.addDialog.saveInvite", locale: locale)) {
                    Task { _ = await viewModel.submitAddMember() }
                }
                .disabled(viewModel.selectedFeishuCandidate == nil || viewModel.isMutating)
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .frame(minWidth: 520)
        .background(Color.ghSurfacePrimary)
    }

    private func editMemberSheet(_ member: MemberRecord) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            Text(MacL10n.string("mac.p19.members.editDialog.title", locale: locale))
                .font(.ghTitle)
                .foregroundStyle(Color.ghTextPrimary)

            TextField(MacL10n.string("mac.p19.members.col.name", locale: locale), text: $viewModel.editMemberName)
                .textFieldStyle(.roundedBorder)

            TextField(MacL10n.string("mac.p19.members.col.department", locale: locale), text: $viewModel.editMemberDepartmentID)
                .textFieldStyle(.roundedBorder)

            Picker(MacL10n.string("mac.p19.members.editDialog.language", locale: locale), selection: $viewModel.editMemberLanguage) {
                Text("English").tag("en")
                Text("简体中文").tag("zh-Hans")
            }

            HStack {
                Spacer()
                Button(MacL10n.string("common.cancel", locale: locale)) {
                    viewModel.editingMember = nil
                }
                Button(MacL10n.string("common.save", locale: locale)) {
                    Task { await viewModel.submitEditMember() }
                }
                .disabled(viewModel.isMutating)
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .frame(minWidth: 440)
        .background(Color.ghSurfacePrimary)
    }

    private func deactivateMemberSheet(_ member: MemberRecord) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            Text(MacL10n.string("mac.p19.members.action.deactivate", locale: locale))
                .font(.ghTitle)
                .foregroundStyle(Color.ghStatusCritical)

            Text(viewModel.deactivateConfirmationText(for: member, locale: locale))
                .font(.ghBody)
                .foregroundStyle(Color.ghTextPrimary)

            TextField(
                MacL10n.string("mac.p19.members.deactivate.typeName", locale: locale, args: [member.name]),
                text: $viewModel.deactivateConfirmNameInput
            )
            .textFieldStyle(.roundedBorder)

            TextField(
                MacL10n.string("mac.p19.members.deactivate.reasonPlaceholder", locale: locale),
                text: $viewModel.deactivateReasonInput
            )
            .textFieldStyle(.roundedBorder)

            if let err = viewModel.deactivateValidationError {
                Text(err)
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghStatusCritical)
            }

            HStack {
                Spacer()
                Button(MacL10n.string("common.cancel", locale: locale)) {
                    viewModel.deactivatingMember = nil
                }
                Button(MacL10n.string("mac.p19.members.action.deactivate", locale: locale), role: .destructive) {
                    Task { _ = await viewModel.confirmDeactivateMember(locale: locale) }
                }
                .disabled(viewModel.deactivateConfirmNameInput != member.name || viewModel.isMutating)
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .frame(minWidth: 500)
        .background(Color.ghSurfacePrimary)
    }
}

// MARK: - Tab 2: Roles + "Who can do what" (角色 / 谁能做什么)

public struct AdminPeopleRolesTabView: View {
    @Bindable public var viewModel: AdminPeopleViewModel
    public let locale: GuildLocale
    @State private var copiedCSV: Bool = false

    public init(viewModel: AdminPeopleViewModel, locale: GuildLocale) {
        self.viewModel = viewModel
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                Picker("", selection: $viewModel.rolesSubTab) {
                    Text(MacL10n.string("mac.p19.roles.subtab.grants", locale: locale)).tag(RolesSubTab.grants)
                    Text(MacL10n.string("roles.matrix.title", locale: locale)).tag(RolesSubTab.matrix)
                }
                .pickerStyle(.segmented)
                .frame(maxWidth: 320)

                Spacer()

                if viewModel.rolesSubTab == .grants {
                    Button(MacL10n.string("admin.roles.grant", locale: locale)) {
                        if let firstRole = viewModel.actorGrantableRoles.first {
                            viewModel.grantSelectedRole = firstRole
                            viewModel.syncDefaultGrantScope(for: firstRole)
                        }
                        viewModel.grantValidationError = nil
                        viewModel.isGrantRolePresented = true
                    }
                    .disabled(!viewModel.isAdmin || viewModel.actorGrantableRoles.isEmpty || viewModel.isMutating)
                    .help(viewModel.isAdmin ? "" : viewModel.readOnlyTooltip(locale: locale))
                }
            }

            if viewModel.rolesSubTab == .grants {
                grantsContentView
            } else {
                whoCanDoWhatView
            }
        }
        .sheet(isPresented: $viewModel.isGrantRolePresented) {
            grantRoleSheet
        }
    }

    private var grantsContentView: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            // Pending two-person requests (e.g., "Waiting for a second super admin")
            if !viewModel.pendingTwoPerson.isEmpty {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    Text(MacL10n.string("mac.p19.roles.pendingTwoPerson", locale: locale))
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghTextPrimary)

                    ForEach(viewModel.pendingTwoPerson) { req in
                        HStack(spacing: GuildTokens.Spacing.s3) {
                            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                                Text(req.summary)
                                    .font(.ghLabel)
                                    .foregroundStyle(Color.ghTextPrimary)
                                GuildStatusBadge(
                                    MacL10n.string("mac.p19.roles.waitingSecondSuperAdmin", locale: locale),
                                    tone: .warning,
                                    icon: .clockEta
                                )
                            }
                            Spacer()
                            if req.initiator.memberID == viewModel.currentMemberID {
                                Text(MacL10n.string("admin.roles.selfConfirm", locale: locale))
                                    .font(.ghCaption)
                                    .foregroundStyle(Color.ghTextSecondary)
                            } else if viewModel.isSuperAdmin {
                                Button(MacL10n.string("mac.p19.roles.approveSecond", locale: locale)) {
                                    Task { _ = await viewModel.confirmTwoPerson(requestID: req.id, locale: locale) }
                                }
                                .disabled(viewModel.isMutating)
                            }
                            if viewModel.isAdmin {
                                Button(MacL10n.string("mac.p19.roles.cancelRequest", locale: locale)) {
                                    Task { await viewModel.cancelTwoPerson(requestID: req.id) }
                                }
                                .disabled(viewModel.isMutating)
                            }
                        }
                        .padding(GuildTokens.Spacing.s3)
                        .background(Color.ghStatusWaitingTint)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                }
                .guildCardStyle()
            }

            // Grants table
            if viewModel.visibleRoleGrants.isEmpty {
                GuildEmptyStateView(
                    icon: .lock,
                    title: MacL10n.string("admin.p19.tab.roles", locale: locale),
                    detail: MacL10n.string("mac.p19.roles.empty", locale: locale)
                )
                .guildCardStyle()
            } else {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    ForEach(viewModel.visibleRoleGrants, id: \.grantID) { grant in
                        HStack(spacing: GuildTokens.Spacing.s3) {
                            let mName = viewModel.members.first(where: { $0.id == grant.memberID })?.name ?? grant.memberID
                            Text(mName)
                                .font(.ghLabel)
                                .foregroundStyle(Color.ghTextPrimary)
                                .frame(minWidth: 100, alignment: .leading)

                            AdminRoleChipView(roleName: grant.role, scope: grant.scope, locale: locale)

                            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                                Text(grant.reason.isEmpty ? "—" : grant.reason)
                                    .font(.ghBodyCompact)
                                    .foregroundStyle(Color.ghTextPrimary)
                                let expText = grant.expiresAt.map { GuildL10n.formatShortDate(unixMs: $0, locale: locale) }
                                    ?? MacL10n.string("mac.p19.roles.noExpiry", locale: locale)
                                Text("\(grant.grantedBy) · \(EffectivePermissionRow.formatISODate(grant.grantedAt)) · \(expText)")
                                    .font(.ghCaption)
                                    .foregroundStyle(Color.ghTextSecondary)
                            }

                            Spacer()

                            if grant.role != Guildhall_V1_Role.member.protoEnumName {
                                Button(MacL10n.string("admin.roles.revoke", locale: locale), role: .destructive) {
                                    Task { _ = await viewModel.revokeGrant(grant) }
                                }
                                .disabled(!viewModel.isAdmin || viewModel.isMutating)
                                .help(viewModel.isAdmin ? "" : viewModel.readOnlyTooltip(locale: locale))
                            }
                        }
                        .padding(GuildTokens.Spacing.s3)
                        .background(Color.ghSurfaceSecondary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                }
                .guildCardStyle()
            }

            // Owner-only Transfer ownership section
            if viewModel.isOwner {
                ownerTransferCard
            }
        }
    }

    private var ownerTransferCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildIcon.admin.swiftUIImage
                    .foregroundStyle(Color.ghAccentAi)
                Text(MacL10n.string("mac.p19.roles.ownerSection.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
            }

            Text(MacL10n.string("mac.p19.roles.ownerSection.note24h", locale: locale))
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghTextSecondary)

            if let pending = viewModel.pendingOwnershipTransfer {
                GuildStatusBadge(
                    MacL10n.string("admin.owner.transferPending", locale: locale, args: [pending.to?.name ?? "", "24"]),
                    tone: .warning,
                    icon: .clockEta
                )
            } else if viewModel.eligibleOwnershipTargets.isEmpty {
                Text(MacL10n.string("mac.p19.roles.ownerSection.noTargets", locale: locale))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
            } else {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    Picker(
                        MacL10n.string("mac.p19.roles.ownerSection.target", locale: locale),
                        selection: $viewModel.ownershipTargetMemberID
                    ) {
                        ForEach(viewModel.eligibleOwnershipTargets) { m in
                            Text(m.name).tag(m.id)
                        }
                    }
                    .frame(maxWidth: 260)

                    Button(MacL10n.string("mac.p19.roles.ownerSection.button", locale: locale)) {
                        Task { await viewModel.submitOwnershipTransfer() }
                    }
                    .disabled(viewModel.ownershipTargetMemberID.isEmpty || viewModel.isMutating)
                }
            }
        }
        .guildCardStyle()
    }

    private var whoCanDoWhatView: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                Text(MacL10n.string("roles.matrix.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                Button(MacL10n.string(copiedCSV ? "mac.p19.roles.matrix.copiedCSV" : "mac.p19.roles.matrix.copyCSV", locale: locale)) {
                    let csv = viewModel.effectivePermissionsCSV(locale: locale)
                    #if canImport(AppKit)
                    NSPasteboard.general.clearContents()
                    NSPasteboard.general.setString(csv, forType: .string)
                    #endif
                    copiedCSV = true
                }
            }

            Text(MacL10n.string("mac.p19.roles.matrix.readOnlyNote", locale: locale))
                .font(.ghCaption)
                .foregroundStyle(Color.ghTextSecondary)

            HStack(spacing: GuildTokens.Spacing.s2) {
                Picker(MacL10n.string("mac.p19.roles.matrix.member", locale: locale), selection: $viewModel.matrixMemberID) {
                    ForEach(viewModel.visibleMembers) { m in
                        Text(m.name).tag(m.id)
                    }
                }
                .frame(maxWidth: 220)
                .onChange(of: viewModel.matrixMemberID) { _, _ in
                    Task { await viewModel.loadEffectivePermissions() }
                }

                Picker(MacL10n.string("mac.p19.roles.matrix.scope", locale: locale), selection: $viewModel.matrixScope) {
                    Text(MacL10n.string("mac.p19.roles.matrix.scopeAll", locale: locale)).tag("all")
                    ForEach(viewModel.appStore.projectStore.projects) { proj in
                        Text("project:\(proj.id)").tag("project:\(proj.id)")
                    }
                }
                .frame(maxWidth: 220)
                .onChange(of: viewModel.matrixScope) { _, _ in
                    Task { await viewModel.loadEffectivePermissions() }
                }

                TextField(
                    MacL10n.string("mac.p19.roles.matrix.search", locale: locale),
                    text: $viewModel.matrixSearchQuery
                )
                .textFieldStyle(.roundedBorder)
            }

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                ForEach(viewModel.filteredEffectivePermissions) { row in
                    let meta = WP180PermissionCatalog.metadata(for: row.permissionID)
                    HStack(alignment: .center, spacing: GuildTokens.Spacing.s3) {
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                            HStack(spacing: GuildTokens.Spacing.s2) {
                                Text(row.permissionID)
                                    .font(.ghMonoSmall)
                                    .foregroundStyle(Color.ghTextPrimary)
                                if let alias = row.shorthandAlias {
                                    Text("(\(alias))")
                                        .font(.ghMicro)
                                        .foregroundStyle(Color.ghTextMuted)
                                }
                            }
                            Text(meta.plainName(locale: locale))
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                        }
                        Spacer()
                        GuildStatusBadge(
                            MacL10n.string(
                                row.allowed ? "mac.p19.roles.matrix.allowed" : "mac.p19.roles.matrix.notAllowed",
                                locale: locale
                            ),
                            tone: row.allowed ? .success : .neutral
                        )
                        Text(row.formattedSourceGrant(locale: locale))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                            .frame(minWidth: 240, alignment: .trailing)
                    }
                    .padding(.horizontal, GuildTokens.Spacing.s3)
                    .padding(.vertical, GuildTokens.Spacing.s2)
                    .background(Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
                }
            }
        }
        .guildCardStyle()
    }

    private var grantRoleSheet: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            Text(MacL10n.string("mac.p19.roles.grantDialog.title", locale: locale))
                .font(.ghTitle)
                .foregroundStyle(Color.ghTextPrimary)

            Text(MacL10n.string("mac.p19.roles.grantDialog.ceilingNote", locale: locale))
                .font(.ghCaption)
                .foregroundStyle(Color.ghTextSecondary)

            Picker(MacL10n.string("mac.p19.roles.grantDialog.member", locale: locale), selection: $viewModel.grantTargetMemberID) {
                ForEach(viewModel.members) { m in
                    Text(m.name).tag(m.id)
                }
            }

            // Strictly ONLY roles within actorGrantableRoles!
            Picker(MacL10n.string("mac.p19.roles.grantDialog.role", locale: locale), selection: $viewModel.grantSelectedRole) {
                ForEach(viewModel.actorGrantableRoles, id: \.rawValue) { role in
                    Text(MacL10n.string(WP180PermissionCatalog.roleTitleKey(role), locale: locale))
                        .tag(role)
                }
            }
            .onChange(of: viewModel.grantSelectedRole) { _, next in
                viewModel.syncDefaultGrantScope(for: next)
            }

            let scopeKind = WP180PermissionCatalog.scopeKind(for: viewModel.grantSelectedRole)
            if scopeKind == "project" {
                Picker(MacL10n.string("mac.p19.roles.grantDialog.scope", locale: locale), selection: $viewModel.grantScopeValue) {
                    ForEach(viewModel.appStore.projectStore.projects) { proj in
                        Text("project:\(proj.id)").tag("project:\(proj.id)")
                    }
                }
            } else if scopeKind == "department" {
                TextField(MacL10n.string("mac.p19.roles.grantDialog.scope", locale: locale), text: $viewModel.grantScopeValue)
                    .textFieldStyle(.roundedBorder)
            } else {
                HStack {
                    Text(MacL10n.string("mac.p19.roles.grantDialog.scope", locale: locale))
                        .font(.ghLabel)
                    Spacer()
                    GuildStatusBadge("all", tone: .neutral)
                }
            }

            Toggle(MacL10n.string("mac.p19.roles.grantDialog.expiryToggle", locale: locale), isOn: $viewModel.grantHasExpiry)
            if viewModel.grantHasExpiry {
                DatePicker("", selection: $viewModel.grantExpiryDate, displayedComponents: .date)
                    .labelsHidden()
            }

            TextField(MacL10n.string("mac.p19.roles.grantDialog.reason", locale: locale), text: $viewModel.grantReason)
                .textFieldStyle(.roundedBorder)

            if let err = viewModel.grantValidationError {
                Text(err)
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghStatusCritical)
            }

            HStack {
                Spacer()
                Button(MacL10n.string("common.cancel", locale: locale)) {
                    viewModel.isGrantRolePresented = false
                }
                Button(MacL10n.string("admin.roles.grant", locale: locale)) {
                    Task { _ = await viewModel.submitGrantRole(locale: locale) }
                }
                .disabled(viewModel.grantReason.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty || viewModel.isMutating)
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .frame(minWidth: 460)
        .background(Color.ghSurfacePrimary)
    }
}
