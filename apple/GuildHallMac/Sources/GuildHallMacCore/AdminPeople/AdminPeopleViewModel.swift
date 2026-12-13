// GuildHallMacCore — ViewModel for P19 Admin · People, accounts and policies (WP-184, WP-192,
// WP-193, WP-194, WP-198, WP-199).
// Enforces:
// - All 8 V6 tabs in exact spec order, with Tab 7 (Developer info and signing) strictly hidden
//   unless actor holds `release_manager`, `admin`, or `super_admin` (owner).
// - All 4 mandatory states on every tab: Empty, Loading (>150 ms skeleton), Error (Retry + Copy
//   details), Read-only (non-admins see own row/grants only; leads see their projects read-only
//   on Members and editable on Budgets).
// - Strict role grant ceilings, two-person pending approval states, "Who can do what" matrix + CSV,
//   exact deactivation confirmation -> automatic navigation to Handovers tab, on-duty overlap
//   validation + exact routing summary, role-filtered handover reassignment & super_admin-only waive,
//   old/new value confirmation on every audited save, WP-192/193/194 developer accounts / Windows
//   signing / 6-check devinfo remote / checklist wizards, and WP-199 Unlimited budgets default with
//   ZERO budget.warn*/budget.banner*/budget.wait* elements when nil even at 10× usage.

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Observation

public enum RolesSubTab: String, CaseIterable, Sendable, Identifiable {
    case grants
    case matrix

    public var id: String { rawValue }
}

public enum HandoverFilterMode: String, CaseIterable, Sendable, Identifiable {
    case all
    case open
    case completed

    public var id: String { rawValue }
}

/// Confirmation descriptor naming old & new value before committing an audited P19 save.
public struct PendingAuditedChange: Sendable, Equatable, Identifiable {
    public let id: String
    public let fieldLabel: String
    public let oldValue: String
    public let newValue: String
    public let auditAction: String
    public let confirmationText: String
    public let kind: ChangeKind

    public enum ChangeKind: Sendable, Equatable {
        case mergeQueued(enabled: Bool)
        case activeTime(enabled: Bool)
        case promptRetention(days: Int32)
        case policyYAML(yaml: String)
        case automationPolicy(projectID: String, maxAutonomyLevel: AutomationAutonomyLevel, approverRole: String, killSwitchScope: String, expectedVersion: Int64)
        case windowsSigningProvider(kind: Guildhall_V1_WindowsSigningProviderKind)
        case budgetSet(scopeKind: String, scopeID: String, period: String, capMicro: Int64?, capTokens: Int64?)
        case budgetRemove(scopeKind: String, scopeID: String, period: String)
    }

    public init(
        id: String = UUID().uuidString,
        fieldLabel: String,
        oldValue: String,
        newValue: String,
        auditAction: String,
        confirmationText: String,
        kind: ChangeKind
    ) {
        self.id = id
        self.fieldLabel = fieldLabel
        self.oldValue = oldValue
        self.newValue = newValue
        self.auditAction = auditAction
        self.confirmationText = confirmationText
        self.kind = kind
    }
}

@Observable
@MainActor
public final class AdminPeopleViewModel {
    public let appStore: AppStore
    public let service: any AdminPeopleServiceClient
    public let providersViewModel: ProvidersViewModel
    public let skeletonDelayNs: UInt64

    // Navigation & tab state
    public var selectedTab: AdminPeopleTab
    public private(set) var tabStates: [AdminPeopleTab: AdminTabLoadState] = [
        .members: .idle,
        .roles: .idle,
        .onduty: .idle,
        .handovers: .idle,
        .policies: .idle,
        .providers: .idle,
        .signing: .idle,
        .budgets: .idle,
    ]
    public var onSelectTabRoute: ((AdminPeopleTab) -> Void)?

    // Tab 1: Members
    public var members: [MemberRecord] = []
    public var feishuCandidates: [FeishuCandidateItem] = []
    public var memberSearchQuery: String = ""
    public var memberStatusFilter: String = "" // "" = all
    public var memberRoleFilter: String = "" // "" = all
    public var memberDepartmentFilter: String = "" // "" = all

    // Add member dialog
    public var isAddMemberPresented: Bool = false
    public var addMemberFeishuQuery: String = ""
    public var selectedFeishuCandidate: FeishuCandidateItem?
    public var addMemberSelectedRoles: Set<Guildhall_V1_Role> = []
    public var addMemberSelectedProjects: Set<String> = []
    public var addMemberDepartmentID: String = ""
    public var addMemberSendInvite: Bool = true

    // Edit member dialog
    public var editingMember: MemberRecord?
    public var editMemberName: String = ""
    public var editMemberDepartmentID: String = ""
    public var editMemberLanguage: String = "en"
    public var editMemberProjects: Set<String> = []

    // Deactivate confirmation sheet
    public var deactivatingMember: MemberRecord?
    public var deactivateConfirmNameInput: String = ""
    public var deactivateReasonInput: String = ""
    public var deactivateValidationError: String?

    // Tab 2: Roles & "Who can do what"
    public var rolesSubTab: RolesSubTab = .grants
    public var roleGrants: [RoleGrantRecord] = []
    public var pendingTwoPerson: [TwoPersonActionItem] = []
    public var pendingOwnershipTransfer: OwnershipTransferRecord?
    public var isGrantRolePresented: Bool = false
    public var grantTargetMemberID: String = ""
    public var grantSelectedRole: Guildhall_V1_Role = .developer
    public var grantScopeValue: String = "all"
    public var grantHasExpiry: Bool = false
    public var grantExpiryDate: Date = Date().addingTimeInterval(30 * 86_400)
    public var grantReason: String = ""
    public var grantValidationError: String?
    public var ownershipTargetMemberID: String = ""

    // "Who can do what" sub-view
    public var matrixMemberID: String = ""
    public var matrixScope: String = "all"
    public var matrixSearchQuery: String = ""
    public var effectivePermissions: [EffectivePermissionRow] = []

    // Tab 3: On-duty
    public var onDutyNow: OnDutyNowState = OnDutyNowState()
    public var onDutyRoster: OnDutyRosterItem?
    public var onDutyDraft: OnDutyRosterItem = OnDutyRosterItem()
    public var onDutySlotsDraft: [OnDutySlotItem] = []
    public var onDutyFieldErrors: [OnDutyFieldError] = []
    public var lastTestAlertResult: OnDutyTestAlertResult?

    // Tab 4: Handovers
    public var handovers: [HandoverChecklist] = []
    public var handoverFilter: HandoverFilterMode = .all
    public var selectedHandoverID: String?
    public var reassignSelectionByItemID: [String: String] = [:]
    public var waiveNoteByItemID: [String: String] = [:]

    // Tab 5: Policies
    public var policies: PoliciesTabPayload = PoliciesTabPayload()
    public var promptRetentionInput: String = "180"
    public var promptRetentionError: String?
    public var policyYAMLDraft: String = ""
    public var isPublishNoticePresented: Bool = false
    public var publishNoticeEN: String = ""
    public var publishNoticeZH: String = ""
    public var publishNoticeError: String?

    // Tab 7: Developer info, signing & checklist wizards (WP-192 / WP-193 / WP-194)
    public var appleAccount: AppleAccountDraft = AppleAccountDraft()
    public var googlePlayAccount: GooglePlayAccountDraft = GooglePlayAccountDraft()
    public var playInternalFieldError: String?
    public var windowsSigning: WindowsSigningStateItem = WindowsSigningStateItem()
    public var windowsProviderDraft: Guildhall_V1_WindowsSigningProviderKind = .none
    public var windowsPfxPathDraft: String = ""
    public var windowsThumbprintDraft: String = ""
    public var windowsTimestampURLDraft: String = ""
    public var credentialExpiries: [CredentialExpiryItem] = []
    public var signingMaintenance: DevinfoMaintenanceState = DevinfoMaintenanceState()
    public var maintenanceKindDraft: Guildhall_V1_SigningMaintenanceKind = .matchRenew
    public var maintenanceAppKeyDraft: String = "guild-hall"
    public var maintenanceReasonDraft: String = ""
    public var devinfoRemote: DevinfoRemoteState = DevinfoRemoteState()
    public var devinfoTokenDraft: String = ""
    public var checklistRuns: [ChecklistRunItem] = []
    public var activeChecklistRunID: String?
    public var wizardAppKeyInput: String = ""
    public var wizardMemberIDInput: String = ""

    // Tab 8: Budgets (WP-199 Unlimited default)
    public var budgets: [BudgetRowItem] = []
    public var editingBudgetRow: BudgetRowItem?
    public var budgetLimitInput: String = ""
    public var budgetLimitUnit: BudgetLimitUnit = .currencyUSD
    public var budgetValidationError: String?

    // Shared confirmation & mutation feedback
    public var pendingAuditedChange: PendingAuditedChange?
    public private(set) var isMutating: Bool = false
    public var actionError: String?
    public var actionNotice: String?

    public init(
        appStore: AppStore,
        initialTab: AdminPeopleTab = .members,
        service: (any AdminPeopleServiceClient)? = nil,
        providersService: (any ProvidersServiceClient)? = nil,
        skeletonDelayNs: UInt64 = 150_000_000
    ) {
        self.appStore = appStore
        self.skeletonDelayNs = skeletonDelayNs

        if let service {
            self.service = service
        } else if let rpc = appStore.rpcClient {
            self.service = RPCAdminPeopleServiceClient(rpc: rpc)
        } else {
            self.service = FakeAdminPeopleServiceClient()
        }

        self.providersViewModel = ProvidersViewModel(appStore: appStore, service: providersService)

        let roles = MacMemberRoleSet.from(
            member: appStore.currentMember,
            effectiveRoleNames: appStore.effectiveRoleNames,
            isOwner: appStore.isOwner
        )
        if initialTab == .signing && !roles.canViewSigningCard {
            self.selectedTab = .members
        } else {
            self.selectedTab = initialTab
        }
    }

    // MARK: - Role Evaluation & Visibility Rules

    public var roleSet: MacMemberRoleSet {
        MacMemberRoleSet.from(
            member: appStore.currentMember,
            effectiveRoleNames: appStore.effectiveRoleNames,
            isOwner: appStore.isOwner
        )
    }

    public var currentMemberID: String { appStore.currentMember?.id ?? "" }
    public var isOwner: Bool { roleSet.isOwner }
    public var isSuperAdmin: Bool { roleSet.isSuperAdmin }
    public var isAdmin: Bool { roleSet.isAdmin }
    public var isReleaseManager: Bool { roleSet.isReleaseManager }
    public var isLeadOnly: Bool { !isAdmin && roleSet.isLeadOrHigher }

    /// Tab 7 (Developer info and signing) is visible ONLY to `release_manager`, `admin`, `super_admin` (and owner).
    public var canViewSigningTab: Bool { roleSet.canViewSigningCard }

    /// Exact V6 8-tab order, with Tab 7 omitted for roles without signing visibility (WP-192 Acceptance e).
    public var visibleTabs: [AdminPeopleTab] {
        AdminPeopleTab.allCases.filter { tab in
            if tab == .signing { return canViewSigningTab }
            return true
        }
    }

    /// Strict role grant ceiling for the current actor (WP-184 Acceptance b).
    public var actorGrantableRoles: [Guildhall_V1_Role] {
        WP180PermissionCatalog.grantableRoles(for: roleSet)
    }

    /// Projects led by the current actor (for project-scoped lead read-only Members & editable Budgets).
    public var actorLedProjectIDs: Set<String> {
        var ids = Set<String>()
        if let member = appStore.currentMember {
            for grant in member.roles {
                let r = WP180PermissionCatalog.roleFromProtoEnumName(grant.role)
                if (r == .lead || r == .deptLead), grant.scope.hasPrefix("project:") {
                    ids.insert(String(grant.scope.dropFirst("project:".count)))
                }
            }
            if ids.isEmpty && isLeadOnly {
                ids.formUnion(member.projectIDs)
            }
        }
        return ids
    }

    public func isTabReadOnly(_ tab: AdminPeopleTab) -> Bool {
        switch tab {
        case .signing:
            return !canViewSigningTab
        case .budgets:
            return !(isAdmin || isLeadOnly)
        default:
            return !isAdmin
        }
    }

    public func canEditBudgetRow(_ row: BudgetRowItem) -> Bool {
        if isAdmin { return true }
        if isLeadOnly {
            return row.scopeKind == "project" && actorLedProjectIDs.contains(row.scopeID)
        }
        return false
    }

    public func canDeactivateMember(_ target: MemberRecord) -> Bool {
        guard isAdmin else { return false }
        if target.isOwner { return false }
        let targetRoles = MacMemberRoleSet.from(member: target, effectiveRoleNames: [], isOwner: target.isOwner)
        if targetRoles.isAdmin && !isSuperAdmin {
            return false
        }
        return target.status != Guildhall_V1_MemberStatus.deactivated.protoEnumName
    }

    public func readOnlyTooltip(locale: GuildLocale) -> String {
        MacL10n.string("mac.admin.readOnlyTooltip", locale: locale)
    }

    public func selectTab(_ tab: AdminPeopleTab) {
        if tab == .signing && !canViewSigningTab {
            selectedTab = .members
            return
        }
        selectedTab = tab
        onSelectTabRoute?(tab)
    }

    // MARK: - 4-State Loading Engine (>150 ms Skeleton + Error Retry/Copy Details)

    public func loadTab(_ tab: AdminPeopleTab, locale: GuildLocale = .en) async {
        if tab == .signing && !canViewSigningTab {
            tabStates[.signing] = .idle
            return
        }
        tabStates[tab] = .loading(showSkeleton: false)

        let delay = skeletonDelayNs
        let skeletonTask = Task { @MainActor [weak self] in
            if delay > 0 {
                try? await Task.sleep(nanoseconds: delay)
            }
            guard !Task.isCancelled, let self else { return }
            if case .loading(false) = self.tabStates[tab] {
                self.tabStates[tab] = .loading(showSkeleton: true)
            }
        }
        defer { skeletonTask.cancel() }

        do {
            switch tab {
            case .members:
                let payload = try await service.loadMembers(query: "", includeFeishuCandidates: false)
                self.members = payload.members

            case .roles:
                let membersPayload = try await service.loadMembers(query: "", includeFeishuCandidates: false)
                self.members = membersPayload.members
                let payload = try await service.loadRolesTab()
                self.roleGrants = payload.grants
                self.pendingTwoPerson = payload.pendingTwoPerson
                self.pendingOwnershipTransfer = payload.pendingTransfer
                if matrixMemberID.isEmpty {
                    matrixMemberID = currentMemberID.isEmpty ? (members.first?.id ?? "") : currentMemberID
                }
                if grantTargetMemberID.isEmpty {
                    grantTargetMemberID = members.first?.id ?? ""
                }
                if let firstGrantable = actorGrantableRoles.first, !actorGrantableRoles.contains(grantSelectedRole) {
                    grantSelectedRole = firstGrantable
                    syncDefaultGrantScope(for: firstGrantable)
                }
                if !matrixMemberID.isEmpty {
                    self.effectivePermissions = try await service.getEffectivePermissions(memberID: matrixMemberID, scope: matrixScope)
                }

            case .onduty:
                let membersPayload = try await service.loadMembers(query: "", includeFeishuCandidates: false)
                self.members = membersPayload.members
                let payload = try await service.loadOnDutyTab()
                self.onDutyNow = payload.now
                self.onDutyRoster = payload.roster
                if let roster = payload.roster {
                    self.onDutyDraft = roster
                }
                self.onDutySlotsDraft = payload.slots

            case .handovers:
                let membersPayload = try await service.loadMembers(query: "", includeFeishuCandidates: false)
                self.members = membersPayload.members
                let loaded = try await service.loadHandovers()
                self.handovers = loaded
                if selectedHandoverID == nil || !loaded.contains(where: { $0.id == selectedHandoverID }) {
                    self.selectedHandoverID = loaded.first?.id
                }

            case .policies:
                let payload = try await service.loadPoliciesTab()
                self.policies = payload
                self.promptRetentionInput = String(payload.promptRetentionDays)
                self.policyYAMLDraft = payload.policyYAML
                appStore.promptRetentionDays = payload.promptRetentionDays
                appStore.activeTimeEnabled = payload.activeTimeEnabled

            case .providers:
                if let fake = service as? FakeAdminPeopleServiceClient {
                    let delayNs = await fake.simulatedDelayNs
                    if delayNs > 0 { try await Task.sleep(nanoseconds: delayNs) }
                    let unavailable = await fake.simulatedUnavailableTabs
                    if unavailable.contains(.providers) {
                        throw GuildError(code: .unavailable, reason: .backendDown, message: "unavailable")
                    }
                }
                await providersViewModel.load()
                if let err = providersViewModel.errorMessage {
                    throw GuildError(code: .unavailable, reason: .backendDown, message: err)
                }

            case .signing:
                let payload = try await service.loadSigningTab()
                self.appleAccount = payload.appleAccount
                self.googlePlayAccount = payload.googlePlayAccount
                self.windowsSigning = payload.windowsSigning
                self.windowsProviderDraft = payload.windowsSigning.provider
                self.windowsPfxPathDraft = payload.windowsSigning.pfxDevinfoPath
                self.windowsThumbprintDraft = payload.windowsSigning.thumbprint
                self.windowsTimestampURLDraft = payload.windowsSigning.timestampURL
                self.credentialExpiries = payload.expiries
                self.signingMaintenance = payload.maintenance
                self.devinfoRemote = payload.devinfoRemote
                self.checklistRuns = payload.checklists
                if activeChecklistRunID == nil {
                    self.activeChecklistRunID = payload.checklists.first?.id
                }

            case .budgets:
                let loaded = try await service.loadBudgetsTab()
                self.budgets = loaded
            }

            tabStates[tab] = .loaded
        } catch {
            let sectionName = MacL10n.string(tab.titleKey, locale: locale)
            let reason = error.localizedDescription
            let details = "section=\(tab.rawValue)\nerror=\(String(describing: error))"
            tabStates[tab] = .error(section: sectionName, reason: reason, details: details)
        }
    }

    public func loadVisibleTabs(locale: GuildLocale = .en) async {
        for tab in visibleTabs {
            await loadTab(tab, locale: locale)
        }
    }

    public func formattedErrorMessage(for tab: AdminPeopleTab, locale: GuildLocale) -> String? {
        guard case .error(let section, let reason, _) = tabStates[tab] else { return nil }
        return MacL10n.string("mac.admin.error", locale: locale, args: [section, reason])
    }

    public func errorDetails(for tab: AdminPeopleTab) -> String? {
        guard case .error(_, _, let details) = tabStates[tab] else { return nil }
        return details
    }

    public func isTabEmpty(_ tab: AdminPeopleTab) -> Bool {
        switch tab {
        case .members:
            return visibleMembers.isEmpty
        case .roles:
            return visibleRoleGrants.isEmpty && pendingTwoPerson.isEmpty
        case .onduty:
            return onDutyRoster == nil && !onDutyNow.rosterConfigured
        case .handovers:
            return handovers.isEmpty
        case .policies:
            return policies.privacyNoticeVersions.isEmpty && policies.policyYAML.isEmpty
        case .providers:
            return providersViewModel.accounts.isEmpty && providersViewModel.bindings.isEmpty
        case .signing:
            return appleAccount.status == .unconfigured
                && googlePlayAccount.status == .unconfigured
                && devinfoRemote.url.isEmpty
                && signingMaintenance.pinCommitSHA.isEmpty
                && credentialExpiries.isEmpty
        case .budgets:
            return visibleBudgets.isEmpty
        }
    }

    // MARK: - Tab 1: Members Logic

    public var availableDepartments: [String] {
        let names = Set(members.map(\.departmentName).filter { !$0.isEmpty })
        return Array(names).sorted()
    }

    /// Role-scoped + filtered members list (WP-184 steps 1–2).
    public var visibleMembers: [MemberRecord] {
        let roleScoped: [MemberRecord]
        if isAdmin {
            roleScoped = members
        } else if isLeadOnly {
            let led = actorLedProjectIDs
            roleScoped = members.filter { m in
                m.id == currentMemberID || !led.isDisjoint(with: Set(m.projectIDs))
            }
        } else {
            roleScoped = members.filter { $0.id == currentMemberID }
        }

        let q = memberSearchQuery.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        return roleScoped.filter { m in
            if !memberStatusFilter.isEmpty && m.status != memberStatusFilter {
                return false
            }
            if !memberRoleFilter.isEmpty && !m.roles.contains(where: { $0.role == memberRoleFilter }) {
                return false
            }
            if !memberDepartmentFilter.isEmpty && m.departmentName != memberDepartmentFilter {
                return false
            }
            if !q.isEmpty {
                let hay = "\(m.name) \(m.feishuOpenID) \(m.departmentName) \(m.projectIDs.joined(separator: " "))".lowercased()
                if !hay.contains(q) { return false }
            }
            return true
        }
    }

    public func memberStatusLabelKey(_ status: String) -> String {
        switch status {
        case Guildhall_V1_MemberStatus.invited.protoEnumName:
            return "member.status.invited"
        case Guildhall_V1_MemberStatus.deactivated.protoEnumName:
            return "member.status.deactivated"
        default:
            return "member.status.active"
        }
    }

    public func memberStatusTone(_ status: String) -> GuildBadgeTone {
        switch status {
        case Guildhall_V1_MemberStatus.invited.protoEnumName: return .info
        case Guildhall_V1_MemberStatus.deactivated.protoEnumName: return .neutral
        default: return .success
        }
    }

    public func searchFeishuCandidates() async {
        guard isAdmin else { return }
        do {
            let payload = try await service.loadMembers(query: addMemberFeishuQuery, includeFeishuCandidates: true)
            self.feishuCandidates = payload.feishuCandidates
            if selectedFeishuCandidate == nil {
                selectedFeishuCandidate = payload.feishuCandidates.first
                if let cand = selectedFeishuCandidate {
                    addMemberDepartmentID = cand.departmentID
                }
            }
        } catch {
            actionError = error.localizedDescription
        }
    }

    @discardableResult
    public func submitAddMember() async -> MemberRecord? {
        guard isAdmin, let cand = selectedFeishuCandidate else { return nil }
        // Strictly intersect selected roles with actor's grant ceiling.
        let allowedSet = Set(actorGrantableRoles)
        let roleDrafts: [RoleGrantDraft] = addMemberSelectedRoles
            .filter { allowedSet.contains($0) }
            .map { role in
                let scope: String
                switch WP180PermissionCatalog.scopeKind(for: role) {
                case "project":
                    let proj = addMemberSelectedProjects.sorted().first ?? (appStore.projectStore.projects.first?.id ?? "alpha")
                    scope = "project:\(proj)"
                case "department":
                    let dept = addMemberDepartmentID.isEmpty ? (cand.departmentID.isEmpty ? "dept_eng" : cand.departmentID) : addMemberDepartmentID
                    scope = "department:\(dept)"
                default:
                    scope = "all"
                }
                return RoleGrantDraft(role: role, scope: scope)
            }

        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let created = try await service.provisionMember(
                feishuOpenID: cand.openID,
                feishuUnionID: cand.unionID,
                name: cand.name,
                departmentID: addMemberDepartmentID.isEmpty ? cand.departmentID : addMemberDepartmentID,
                roles: roleDrafts,
                projectIDs: Array(addMemberSelectedProjects).sorted(),
                sendInvite: addMemberSendInvite
            )
            members.append(created)
            feishuCandidates.removeAll { $0.openID == cand.openID }
            selectedFeishuCandidate = nil
            addMemberSelectedRoles = []
            addMemberSelectedProjects = []
            isAddMemberPresented = false
            return created
        } catch {
            actionError = error.localizedDescription
            return nil
        }
    }

    public func beginEditMember(_ member: MemberRecord) {
        guard isAdmin else { return }
        editingMember = member
        editMemberName = member.name
        editMemberDepartmentID = member.departmentID
        editMemberLanguage = member.language.isEmpty ? "en" : member.language
        editMemberProjects = Set(member.projectIDs)
    }

    public func submitEditMember() async {
        guard isAdmin, let target = editingMember else { return }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let updated = try await service.updateMember(
                memberID: target.id,
                expectedVersion: target.version,
                name: editMemberName,
                departmentID: editMemberDepartmentID,
                language: editMemberLanguage,
                projectIDs: Array(editMemberProjects).sorted()
            )
            if let idx = members.firstIndex(where: { $0.id == updated.id }) {
                members[idx] = updated
            }
            editingMember = nil
        } catch {
            actionError = error.localizedDescription
        }
    }

    /// Exact WP-184 step 2 deactivation confirmation text (`member.deactivate.confirm`).
    public func deactivateConfirmationText(for member: MemberRecord, locale: GuildLocale) -> String {
        MacL10n.string("member.deactivate.confirm", locale: locale, args: [member.name])
    }

    public func beginDeactivateMember(_ member: MemberRecord) {
        guard canDeactivateMember(member) else { return }
        deactivatingMember = member
        deactivateConfirmNameInput = ""
        deactivateReasonInput = ""
        deactivateValidationError = nil
    }

    /// Confirms member deactivation and automatically switches P19 to the Handovers tab on the new handover!
    @discardableResult
    public func confirmDeactivateMember(locale: GuildLocale = .en) async -> DeactivateMemberOutcome? {
        guard let target = deactivatingMember, canDeactivateMember(target) else { return nil }
        guard deactivateConfirmNameInput == target.name else {
            deactivateValidationError = MacL10n.string("mac.p19.members.deactivate.nameMismatch", locale: locale, args: [target.name])
            return nil
        }
        isMutating = true
        actionError = nil
        deactivateValidationError = nil
        defer { isMutating = false }
        do {
            let outcome = try await service.deactivateMember(
                memberID: target.id,
                reason: deactivateReasonInput,
                confirmName: deactivateConfirmNameInput
            )
            if let idx = members.firstIndex(where: { $0.id == outcome.member.id }) {
                members[idx] = outcome.member
            }
            deactivatingMember = nil
            // WP-184 Acceptance (d): Automatically open the Handovers tab on the newly started handover!
            let updatedHandovers = try await service.loadHandovers()
            self.handovers = updatedHandovers
            self.selectedHandoverID = outcome.handoverID
            self.tabStates[.handovers] = .loaded
            selectTab(.handovers)
            return outcome
        } catch {
            actionError = error.localizedDescription
            return nil
        }
    }

    public func reactivateMember(_ member: MemberRecord, reason: String = "Reactivated by admin") async {
        guard isAdmin else { return }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let updated = try await service.reactivateMember(memberID: member.id, reason: reason)
            if let idx = members.firstIndex(where: { $0.id == updated.id }) {
                members[idx] = updated
            }
        } catch {
            actionError = error.localizedDescription
        }
    }

    public func startHandoverForMember(_ member: MemberRecord) async {
        guard isAdmin else { return }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let h = try await service.startOrGetHandover(memberID: member.id, start: true)
            let all = try await service.loadHandovers()
            self.handovers = all
            self.selectedHandoverID = h.id
            self.tabStates[.handovers] = .loaded
            selectTab(.handovers)
        } catch {
            actionError = error.localizedDescription
        }
    }

    public func openEffectivePermissions(for member: MemberRecord, scope: String = "all") async {
        matrixMemberID = member.id
        matrixScope = scope
        rolesSubTab = .matrix
        selectTab(.roles)
        await loadEffectivePermissions()
    }

    // MARK: - Tab 2: Roles, Two-Person, Transfer Ownership & "Who can do what"

    public var visibleRoleGrants: [RoleGrantRecord] {
        if isAdmin { return roleGrants }
        return roleGrants.filter { $0.memberID == currentMemberID }
    }

    /// Eligible active `super_admin` targets for owner-only Transfer ownership (excluding the owner).
    public var eligibleOwnershipTargets: [MemberRecord] {
        members.filter { m in
            m.id != currentMemberID
                && m.status == Guildhall_V1_MemberStatus.active.protoEnumName
                && m.roles.contains(where: { $0.role == Guildhall_V1_Role.superAdmin.protoEnumName })
        }
    }

    public func syncDefaultGrantScope(for role: Guildhall_V1_Role) {
        switch WP180PermissionCatalog.scopeKind(for: role) {
        case "project":
            let firstProj = appStore.projectStore.projects.first?.id ?? "alpha"
            grantScopeValue = "project:\(firstProj)"
        case "department":
            let firstDept = members.compactMap { $0.departmentID.isEmpty ? nil : $0.departmentID }.first ?? "dept_eng"
            grantScopeValue = "department:\(firstDept)"
        default:
            grantScopeValue = "all"
        }
    }

    @discardableResult
    public func submitGrantRole(locale: GuildLocale = .en) async -> GrantRoleOutcome? {
        guard isAdmin else { return nil }
        guard actorGrantableRoles.contains(grantSelectedRole) else {
            grantValidationError = MacL10n.string("admin.roles.onlySuper", locale: locale)
            return nil
        }
        let cleanReason = grantReason.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !cleanReason.isEmpty else {
            grantValidationError = MacL10n.string("mac.p19.roles.grantDialog.reasonRequired", locale: locale)
            return nil
        }

        isMutating = true
        actionError = nil
        grantValidationError = nil
        defer { isMutating = false }
        do {
            let expMs: Int64? = grantHasExpiry ? Int64(grantExpiryDate.timeIntervalSince1970 * 1000) : nil
            let outcome = try await service.grantRole(
                memberID: grantTargetMemberID,
                role: grantSelectedRole,
                scope: grantScopeValue,
                expiresAtMs: expMs,
                reason: cleanReason
            )
            if let grant = outcome.grant {
                roleGrants.removeAll { $0.grantID == grant.grantID }
                roleGrants.append(grant)
            }
            if let tp = outcome.twoPersonPending {
                pendingTwoPerson.removeAll { $0.id == tp.id }
                pendingTwoPerson.append(tp)
            }
            grantReason = ""
            isGrantRolePresented = false
            return outcome
        } catch {
            grantValidationError = error.localizedDescription
            actionError = error.localizedDescription
            return nil
        }
    }

    @discardableResult
    public func revokeGrant(_ grant: RoleGrantRecord, reason: String = "Revoked in P19") async -> RevokeRoleOutcome? {
        guard isAdmin else { return nil }
        let roleEnum = WP180PermissionCatalog.roleFromProtoEnumName(grant.role)
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let outcome = try await service.revokeRole(
                memberID: grant.memberID,
                role: roleEnum,
                scope: grant.scope,
                reason: reason
            )
            if let tp = outcome.twoPersonPending {
                pendingTwoPerson.removeAll { $0.id == tp.id }
                pendingTwoPerson.append(tp)
            } else {
                roleGrants.removeAll { $0.grantID == grant.grantID }
            }
            return outcome
        } catch {
            actionError = error.localizedDescription
            return nil
        }
    }

    public func confirmTwoPerson(requestID: String, locale: GuildLocale = .en) async -> TwoPersonActionItem? {
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let confirmed = try await service.confirmTwoPersonAction(
                requestID: requestID,
                actingMemberID: currentMemberID,
                actingRoles: roleSet
            )
            let reloaded = try await service.loadRolesTab()
            self.roleGrants = reloaded.grants
            self.pendingTwoPerson = reloaded.pendingTwoPerson
            return confirmed
        } catch {
            if let gErr = error as? GuildError, gErr.reason == .selfConfirm {
                actionError = MacL10n.string("admin.roles.selfConfirm", locale: locale)
            } else {
                actionError = error.localizedDescription
            }
            return nil
        }
    }

    public func cancelTwoPerson(requestID: String, reason: String = "Cancelled by admin") async {
        guard isAdmin else { return }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            _ = try await service.cancelTwoPersonAction(requestID: requestID, reason: reason)
            pendingTwoPerson.removeAll { $0.id == requestID }
        } catch {
            actionError = error.localizedDescription
        }
    }

    public func submitOwnershipTransfer() async {
        guard isOwner, !ownershipTargetMemberID.isEmpty else { return }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let transfer = try await service.startOwnershipTransfer(toMemberID: ownershipTargetMemberID)
            self.pendingOwnershipTransfer = transfer
        } catch {
            actionError = error.localizedDescription
        }
    }

    public func loadEffectivePermissions() async {
        let targetID = matrixMemberID.isEmpty ? currentMemberID : matrixMemberID
        guard !targetID.isEmpty else { return }
        do {
            self.effectivePermissions = try await service.getEffectivePermissions(memberID: targetID, scope: matrixScope)
        } catch {
            actionError = error.localizedDescription
        }
    }

    /// Looks up a row in "Who can do what" by either canonical C7 ID (`hub.operate`) or WP-180 shorthand (`admin.hub`).
    public func effectivePermissionRow(for permissionOrAlias: String) -> EffectivePermissionRow? {
        let canon = WP180PermissionCatalog.canonicalPermissionID(permissionOrAlias)
        return effectivePermissions.first { $0.permissionID == canon || $0.shorthandAlias == permissionOrAlias }
    }

    public var filteredEffectivePermissions: [EffectivePermissionRow] {
        let q = matrixSearchQuery.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        guard !q.isEmpty else { return effectivePermissions }
        return effectivePermissions.filter { row in
            let meta = WP180PermissionCatalog.metadata(for: row.permissionID)
            let hay = "\(row.permissionID) \(row.shorthandAlias ?? "") \(meta.nameEN) \(meta.nameZH)".lowercased()
            return hay.contains(q)
        }
    }

    /// Generates an RFC 4180 CSV export for "Who can do what" ("Copy as CSV").
    public func effectivePermissionsCSV(locale: GuildLocale) -> String {
        var lines: [String] = ["permission_id,name,scope,allowed,source_grant"]
        let allowedText = MacL10n.string("mac.p19.roles.matrix.allowed", locale: locale)
        let notAllowedText = MacL10n.string("mac.p19.roles.matrix.notAllowed", locale: locale)
        for row in filteredEffectivePermissions {
            let meta = WP180PermissionCatalog.metadata(for: row.permissionID)
            let fields = [
                row.permissionID,
                meta.plainName(locale: locale),
                row.scope,
                row.allowed ? allowedText : notAllowedText,
                row.formattedSourceGrant(locale: locale),
            ].map(Self.csvEscape)
            lines.append(fields.joined(separator: ","))
        }
        return lines.joined(separator: "\n")
    }

    private static func csvEscape(_ raw: String) -> String {
        if raw.contains(",") || raw.contains("\"") || raw.contains("\n") {
            return "\"" + raw.replacingOccurrences(of: "\"", with: "\"\"") + "\""
        }
        return raw
    }

    // MARK: - Tab 3: On-Duty Logic

    public func routingSummaryText(locale: GuildLocale) -> String {
        MacL10n.string("onduty.routing", locale: locale)
    }

    public var eligibleOnDutyAdmins: [MemberRecord] {
        members.filter { m in
            m.status == Guildhall_V1_MemberStatus.active.protoEnumName
                && m.roles.contains(where: {
                    $0.role == Guildhall_V1_Role.admin.protoEnumName || $0.role == Guildhall_V1_Role.superAdmin.protoEnumName
                })
        }
    }

    public func validateOnDutyDraft(locale: GuildLocale) -> [OnDutyFieldError] {
        var errors: [OnDutyFieldError] = []
        if onDutyDraft.name.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            errors.append(OnDutyFieldError(
                field: "name",
                reason: "name_required",
                message: MacL10n.string("mac.p19.onduty.err.nameRequired", locale: locale)
            ))
        }
        let hhmm = onDutyDraft.handoffTime.trimmingCharacters(in: .whitespacesAndNewlines)
        let parts = hhmm.split(separator: ":")
        if parts.count != 2 || parts[0].count != 2 || parts[1].count != 2
            || (Int(parts[0]) ?? -1) < 0 || (Int(parts[0]) ?? 24) > 23
            || (Int(parts[1]) ?? -1) < 0 || (Int(parts[1]) ?? 60) > 59
        {
            errors.append(OnDutyFieldError(
                field: "handoff_time",
                reason: "invalid_handoff_time",
                message: MacL10n.string("mac.p19.onduty.err.handoffFormat", locale: locale)
            ))
        }

        if onDutyDraft.rotation == .custom {
            for slot in onDutySlotsDraft where slot.endsAtMs <= slot.startsAtMs {
                errors.append(OnDutyFieldError(
                    field: "slots",
                    reason: "invalid_time_range",
                    message: MacL10n.string("mac.p19.onduty.err.invalidRange", locale: locale)
                ))
            }
            let primaries = onDutySlotsDraft.filter { $0.kind == .primary }.sorted { $0.startsAtMs < $1.startsAtMs }
            for (prev, cur) in zip(primaries, primaries.dropFirst()) {
                if prev.endsAtMs > cur.startsAtMs {
                    errors.append(OnDutyFieldError(
                        field: "slots",
                        reason: "overlapping_primary",
                        message: MacL10n.string(
                            "mac.p19.onduty.err.overlapPrimary",
                            locale: locale,
                            args: [prev.memberName, cur.memberName]
                        )
                    ))
                }
            }
            let backups = onDutySlotsDraft.filter { $0.kind == .backup }.sorted { $0.startsAtMs < $1.startsAtMs }
            for (prev, cur) in zip(backups, backups.dropFirst()) {
                if prev.endsAtMs > cur.startsAtMs {
                    errors.append(OnDutyFieldError(
                        field: "slots",
                        reason: "overlapping_backup",
                        message: MacL10n.string(
                            "mac.p19.onduty.err.overlapBackup",
                            locale: locale,
                            args: [prev.memberName, cur.memberName]
                        )
                    ))
                }
            }
            for p in primaries {
                for b in backups where p.memberID == b.memberID && p.startsAtMs < b.endsAtMs && b.startsAtMs < p.endsAtMs {
                    errors.append(OnDutyFieldError(
                        field: "slots",
                        reason: "same_primary_and_backup",
                        message: MacL10n.string("mac.p19.onduty.err.samePrimaryBackup", locale: locale, args: [p.memberName])
                    ))
                }
            }
        }
        return errors
    }

    @discardableResult
    public func saveOnDutyRoster(locale: GuildLocale = .en) async -> Bool {
        guard isAdmin else { return false }
        let errors = validateOnDutyDraft(locale: locale)
        self.onDutyFieldErrors = errors
        guard errors.isEmpty else { return false }

        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let payload = try await service.saveOnDutyRoster(
                roster: onDutyDraft,
                slots: onDutySlotsDraft,
                expectedVersion: onDutyRoster?.version ?? 0
            )
            self.onDutyRoster = payload.roster
            if let r = payload.roster { self.onDutyDraft = r }
            self.onDutySlotsDraft = payload.slots
            self.onDutyNow = payload.now
            self.onDutyFieldErrors = []
            return true
        } catch {
            actionError = error.localizedDescription
            return false
        }
    }

    @discardableResult
    public func sendOnDutyTestAlert(locale: GuildLocale = .en) async -> OnDutyTestAlertResult? {
        guard isAdmin else { return nil }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let res = try await service.sendOnDutyTestAlert()
            self.lastTestAlertResult = res
            self.actionNotice = MacL10n.string("mac.p19.onduty.testAlertSent", locale: locale, args: [res.routedToName])
            return res
        } catch {
            actionError = error.localizedDescription
            return nil
        }
    }

    // MARK: - Tab 4: Handovers Logic

    public var filteredHandovers: [HandoverChecklist] {
        switch handoverFilter {
        case .open:
            return handovers.filter { !$0.isCompleted }
        case .completed:
            return handovers.filter { $0.isCompleted }
        case .all:
            return handovers
        }
    }

    public var selectedHandover: HandoverChecklist? {
        guard let id = selectedHandoverID else { return filteredHandovers.first }
        return handovers.first { $0.id == id }
    }

    /// Returns active members holding the required role for reassigning `item`, excluding the departing member.
    public func eligibleReassignMembers(for item: HandoverChecklistItem, in handover: HandoverChecklist) -> [MemberRecord] {
        let needed = item.neededRoleRequirement
        return members.filter { m in
            guard m.id != handover.member.memberID else { return false }
            guard m.status == Guildhall_V1_MemberStatus.active.protoEnumName else { return false }
            let set = MacMemberRoleSet.from(member: m, effectiveRoleNames: [], isOwner: m.isOwner)
            switch needed {
            case .builder:
                if let pid = item.projectID, !pid.isEmpty {
                    let hasProjRole = m.roles.contains { g in
                        let r = WP180PermissionCatalog.roleFromProtoEnumName(g.role)
                        let roleOK = (r == .builder || r == .developer || r == .lead || r == .deptLead || r == .admin || r == .superAdmin)
                        return roleOK && (g.scope == "all" || g.scope == "project:\(pid)")
                    }
                    return hasProjRole || set.isAdmin
                }
                return set.isBuilderOrHigher
            case .releaseManager:
                return set.isReleaseManager || set.isOwner
            case .admin:
                return set.isAdmin
            case .lead:
                return set.isLeadOrHigher
            default:
                return true
            }
        }
    }

    public func reassignHandoverItem(_ item: HandoverChecklistItem, toMemberID: String, note: String = "") async {
        guard isAdmin, !toMemberID.isEmpty else { return }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let updated = try await service.resolveHandoverItem(
                itemID: item.id,
                action: .reassign,
                toMemberID: toMemberID,
                note: note,
                actingRoles: roleSet
            )
            upsertHandover(updated)
        } catch {
            actionError = error.localizedDescription
        }
    }

    public func closeHandoverItem(_ item: HandoverChecklistItem, note: String = "") async {
        guard isAdmin else { return }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let updated = try await service.resolveHandoverItem(
                itemID: item.id,
                action: .close,
                toMemberID: nil,
                note: note,
                actingRoles: roleSet
            )
            upsertHandover(updated)
        } catch {
            actionError = error.localizedDescription
        }
    }

    @discardableResult
    public func waiveHandoverItem(_ item: HandoverChecklistItem, note: String, locale: GuildLocale = .en) async -> Bool {
        guard isSuperAdmin else {
            actionError = MacL10n.string("mac.p19.handovers.waiveSuperAdminOnly", locale: locale)
            return false
        }
        let cleanNote = note.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !cleanNote.isEmpty else {
            actionError = MacL10n.string("mac.p19.handovers.waiveNoteRequired", locale: locale)
            return false
        }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let updated = try await service.resolveHandoverItem(
                itemID: item.id,
                action: .waive,
                toMemberID: nil,
                note: cleanNote,
                actingRoles: roleSet
            )
            upsertHandover(updated)
            return true
        } catch {
            actionError = error.localizedDescription
            return false
        }
    }

    public func openRemoveReleaseManagerWizard(for memberID: String) async {
        guard canViewSigningTab else { return }
        selectTab(.signing)
        await startChecklistWizard(kind: .removeReleaseManager, subject: memberID)
    }

    private func upsertHandover(_ updated: HandoverChecklist) {
        if let idx = handovers.firstIndex(where: { $0.id == updated.id }) {
            handovers[idx] = updated
        } else {
            handovers.insert(updated, at: 0)
        }
        selectedHandoverID = updated.id
    }

    // MARK: - Tab 5: Policies Logic (Audited Old/New Value Confirmations)

    public func requestToggleMergeQueued(_ newValue: Bool, locale: GuildLocale = .en) {
        guard isAdmin, newValue != policies.mergeQueuedSameSender else { return }
        let label = MacL10n.string("mac.p19.policies.mergeQueued.title", locale: locale)
        let oldStr = MacL10n.string(policies.mergeQueuedSameSender ? "mac.p19.policies.value.on" : "mac.p19.policies.value.off", locale: locale)
        let newStr = MacL10n.string(newValue ? "mac.p19.policies.value.on" : "mac.p19.policies.value.off", locale: locale)
        let confirmText = MacL10n.string("mac.p19.policies.confirm.body", locale: locale, args: [label, oldStr, newStr, "policy.updated"])
        pendingAuditedChange = PendingAuditedChange(
            fieldLabel: label,
            oldValue: oldStr,
            newValue: newStr,
            auditAction: "policy.updated",
            confirmationText: confirmText,
            kind: .mergeQueued(enabled: newValue)
        )
    }

    public func requestToggleActiveTime(_ newValue: Bool, locale: GuildLocale = .en) {
        guard isAdmin, newValue != policies.activeTimeEnabled else { return }
        let label = MacL10n.string("mac.p19.policies.activeTime.title", locale: locale)
        let oldStr = MacL10n.string(policies.activeTimeEnabled ? "mac.p19.policies.value.on" : "mac.p19.policies.value.off", locale: locale)
        let newStr = MacL10n.string(newValue ? "mac.p19.policies.value.on" : "mac.p19.policies.value.off", locale: locale)
        let confirmText = MacL10n.string("mac.p19.policies.confirm.body", locale: locale, args: [label, oldStr, newStr, "setting.changed"])
        pendingAuditedChange = PendingAuditedChange(
            fieldLabel: label,
            oldValue: oldStr,
            newValue: newStr,
            auditAction: "setting.changed",
            confirmationText: confirmText,
            kind: .activeTime(enabled: newValue)
        )
    }

    public func requestSavePromptRetention(locale: GuildLocale = .en) {
        guard isAdmin else { return }
        guard let parsed = Int32(promptRetentionInput.trimmingCharacters(in: .whitespacesAndNewlines)),
              (30...3650).contains(parsed)
        else {
            promptRetentionError = MacL10n.string("mac.p19.policies.promptRetention.rangeError", locale: locale)
            return
        }
        promptRetentionError = nil
        let label = MacL10n.string("mac.p19.policies.promptRetention.title", locale: locale)
        let oldStr = MacL10n.string("mac.p19.policies.value.days", locale: locale, args: [String(policies.promptRetentionDays)])
        let newStr = MacL10n.string("mac.p19.policies.value.days", locale: locale, args: [String(parsed)])
        let confirmText = MacL10n.string("mac.p19.policies.confirm.body", locale: locale, args: [label, oldStr, newStr, "setting.changed"])
        pendingAuditedChange = PendingAuditedChange(
            fieldLabel: label,
            oldValue: oldStr,
            newValue: newStr,
            auditAction: "setting.changed",
            confirmationText: confirmText,
            kind: .promptRetention(days: parsed)
        )
    }

    public func requestSavePolicyYAML(locale: GuildLocale = .en) {
        guard isSuperAdmin else { return }
        let label = MacL10n.string("mac.p19.policies.yaml.title", locale: locale)
        let oldStr = "v\(policies.policyYAMLVersion)"
        let newStr = "v\(policies.policyYAMLVersion + 1)"
        let confirmText = MacL10n.string("mac.p19.policies.confirm.body", locale: locale, args: [label, oldStr, newStr, "policy.updated"])
        pendingAuditedChange = PendingAuditedChange(
            fieldLabel: label,
            oldValue: oldStr,
            newValue: newStr,
            auditAction: "policy.updated",
            confirmationText: confirmText,
            kind: .policyYAML(yaml: policyYAMLDraft)
        )
    }

    /// WP-305: Stages an audited confirmation naming old & new values before saving a P19 › Policies automation row.
    public func requestSaveAutomationPolicy(
        projectID: String,
        maxAutonomyLevel: AutomationAutonomyLevel,
        approverRole: String,
        killSwitchScope: String,
        locale: GuildLocale = .en
    ) {
        guard isAdmin else { return }
        let existing = policies.automationPolicies.first(where: { $0.projectID == projectID })
        let projectLabel = existing?.projectName ?? projectID
        let oldStr = existing.map { "\($0.maxAutonomyLevel.rawValue) · \($0.approverRole) · \($0.killSwitchScope)" } ?? "—"
        let newStr = "\(maxAutonomyLevel.rawValue) · \(approverRole) · \(killSwitchScope)"
        guard oldStr != newStr else { return }
        let label = "\(MacL10n.string("mac.p19.policies.automation.title", locale: locale)) (\(projectLabel))"
        let confirmText = MacL10n.string("mac.p19.policies.confirm.body", locale: locale, args: [label, oldStr, newStr, "policy.updated"])
        pendingAuditedChange = PendingAuditedChange(
            fieldLabel: label,
            oldValue: oldStr,
            newValue: newStr,
            auditAction: "policy.updated",
            confirmationText: confirmText,
            kind: .automationPolicy(
                projectID: projectID,
                maxAutonomyLevel: maxAutonomyLevel,
                approverRole: approverRole,
                killSwitchScope: killSwitchScope,
                expectedVersion: existing?.version ?? 1
            )
        )
    }

    @discardableResult
    public func submitPublishPrivacyNotice(locale: GuildLocale = .en) async -> Bool {
        guard isAdmin else { return false }
        let en = publishNoticeEN.trimmingCharacters(in: .whitespacesAndNewlines)
        let zh = publishNoticeZH.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !en.isEmpty, !zh.isEmpty else {
            publishNoticeError = MacL10n.string("mac.p19.policies.privacyVersions.bothRequired", locale: locale)
            return false
        }
        publishNoticeError = nil
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let baseVersion = policies.privacyNoticeVersions.first?.version ?? 0
            let updated = try await service.publishPrivacyNotice(textEN: en, textZH: zh, basedOnVersion: baseVersion)
            self.policies = updated
            self.publishNoticeEN = ""
            self.publishNoticeZH = ""
            self.isPublishNoticePresented = false
            return true
        } catch {
            publishNoticeError = error.localizedDescription
            actionError = error.localizedDescription
            return false
        }
    }

    // MARK: - Tab 7: Developer Accounts, Windows Signing, Devinfo & Checklists (WP-192/193/194)

    public func developerAccountStatusText(
        status: Guildhall_V1_DeveloperAccountStatus,
        confirmedBy: String?,
        confirmedAtMs: Int64?,
        lastCheckError: String?,
        locale: GuildLocale
    ) -> String {
        switch status {
        case .configured:
            return MacL10n.string("devacct.status.configured", locale: locale)
        case .confirmed:
            let name = confirmedBy ?? "Admin"
            let date = confirmedAtMs.map { EffectivePermissionRow.formatISODate($0) } ?? "—"
            return MacL10n.string("devacct.status.confirmed", locale: locale, args: [name, date])
        case .failed:
            return MacL10n.string("devacct.status.failed", locale: locale, args: [lastCheckError ?? "unknown error"])
        default:
            return MacL10n.string("devacct.status.unconfigured", locale: locale)
        }
    }

    public func saveAppleAccount() async {
        guard canViewSigningTab else { return }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            self.appleAccount = try await service.saveAppleAccount(appleAccount)
        } catch {
            actionError = error.localizedDescription
        }
    }

    public func checkAppleAccount() async {
        guard canViewSigningTab, let id = appleAccount.id, !id.isEmpty else { return }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let (_, updatedApple, _) = try await service.checkDeveloperAccount(id: id, platform: .apple)
            if let updatedApple { self.appleAccount = updatedApple }
        } catch {
            actionError = error.localizedDescription
        }
    }

    public func confirmAppleAccount() async {
        guard canViewSigningTab, appleAccount.canConfirm, let id = appleAccount.id else { return }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let (updatedApple, _) = try await service.confirmDeveloperAccount(id: id, platform: .apple)
            if let updatedApple { self.appleAccount = updatedApple }
        } catch {
            actionError = error.localizedDescription
        }
    }

    public func saveGooglePlayAccount() async {
        guard canViewSigningTab else { return }
        isMutating = true
        actionError = nil
        playInternalFieldError = nil
        defer { isMutating = false }
        do {
            self.googlePlayAccount = try await service.saveGooglePlayAccount(googlePlayAccount)
        } catch {
            actionError = error.localizedDescription
        }
    }

    /// Blocks turning on Play internal testing unless Google Play account is `confirmed` (WP-192 Acceptance c).
    @discardableResult
    public func setPlayInternalTesting(_ enabled: Bool, locale: GuildLocale = .en) async -> Bool {
        guard canViewSigningTab else { return false }
        if enabled && googlePlayAccount.status != .confirmed {
            playInternalFieldError = MacL10n.string("mac.p19.signing.play.internalBlocked", locale: locale)
            return false
        }
        playInternalFieldError = nil
        googlePlayAccount.playInternalEnabled = enabled
        await saveGooglePlayAccount()
        return actionError == nil
    }

    public func checkGooglePlayAccount() async {
        guard canViewSigningTab, let id = googlePlayAccount.id, !id.isEmpty else { return }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let (_, _, updatedPlay) = try await service.checkDeveloperAccount(id: id, platform: .googlePlay)
            if let updatedPlay { self.googlePlayAccount = updatedPlay }
        } catch {
            actionError = error.localizedDescription
        }
    }

    public func confirmGooglePlayAccount() async {
        guard canViewSigningTab, googlePlayAccount.canConfirm, let id = googlePlayAccount.id else { return }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let (_, updatedPlay) = try await service.confirmDeveloperAccount(id: id, platform: .googlePlay)
            if let updatedPlay { self.googlePlayAccount = updatedPlay }
        } catch {
            actionError = error.localizedDescription
        }
    }

    // Windows Signing (WP-193)

    public static let allWindowsProvidersInOrder: [Guildhall_V1_WindowsSigningProviderKind] = [
        .none, .selfSignedTest, .localPfx, .external,
    ]

    public static func isWindowsProviderSelectable(_ kind: Guildhall_V1_WindowsSigningProviderKind) -> Bool {
        kind != .external && kind != .unspecified
    }

    public func requestWindowsProviderChange(_ nextKind: Guildhall_V1_WindowsSigningProviderKind, locale: GuildLocale = .en) {
        guard canViewSigningTab, Self.isWindowsProviderSelectable(nextKind) else { return }
        let oldLabel = MacL10n.string(WindowsSigningStateItem.labelKey(for: windowsSigning.provider), locale: locale)
        let newLabel = MacL10n.string(WindowsSigningStateItem.labelKey(for: nextKind), locale: locale)
        let confirmText = MacL10n.string("mac.p19.signing.windows.confirmChange", locale: locale, args: [newLabel])
        pendingAuditedChange = PendingAuditedChange(
            fieldLabel: MacL10n.string("mac.p19.signing.windows.title", locale: locale),
            oldValue: oldLabel,
            newValue: newLabel,
            auditAction: "signing.windows_provider_changed",
            confirmationText: confirmText,
            kind: .windowsSigningProvider(kind: nextKind)
        )
    }

    public func createWindowsTestCertificate() async {
        guard canViewSigningTab else { return }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let updated = try await service.createWindowsTestCertificate()
            self.windowsSigning = updated
            self.windowsProviderDraft = updated.provider
        } catch {
            actionError = error.localizedDescription
        }
    }

    @discardableResult
    public func runTestWindowsSigning() async -> TestResultState? {
        guard canViewSigningTab else { return nil }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let result = try await service.testWindowsSigning()
            self.windowsSigning.lastTest = result
            return result
        } catch {
            actionError = error.localizedDescription
            return nil
        }
    }

    public func useLatestDevinfo() async {
        guard canViewSigningTab else { return }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let expected = signingMaintenance.latestRemoteCommit.isEmpty
                ? signingMaintenance.pinCommitSHA
                : signingMaintenance.latestRemoteCommit
            self.signingMaintenance = try await service.useLatestDevinfo(expectedCommit: expected)
        } catch {
            actionError = error.localizedDescription
        }
    }

    public func startSigningMaintenance() async {
        guard canViewSigningTab else { return }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            self.signingMaintenance = try await service.startSigningMaintenance(
                kind: maintenanceKindDraft,
                appKey: maintenanceAppKeyDraft,
                reason: maintenanceReasonDraft.isEmpty ? "Scheduled signing maintenance" : maintenanceReasonDraft
            )
            maintenanceReasonDraft = ""
        } catch {
            actionError = error.localizedDescription
        }
    }

    public func saveDevinfoRemote(generateSSHKey: Bool = false) async {
        guard canViewSigningTab else { return }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let updated = try await service.saveDevinfoRemote(
                url: devinfoRemote.url,
                authKind: devinfoRemote.authKind,
                token: devinfoTokenDraft.isEmpty ? nil : devinfoTokenDraft,
                generateSSHKey: generateSSHKey,
                mirrorEnabled: devinfoRemote.mirrorEnabled,
                mirrorOrg: devinfoRemote.mirrorOrg,
                mirrorTeam: devinfoRemote.mirrorTeam,
                confirmHostKey: devinfoRemote.hostKeyFingerprint.isEmpty ? nil : devinfoRemote.hostKeyFingerprint,
                expectedVersion: devinfoRemote.version
            )
            self.devinfoRemote = updated
            self.devinfoTokenDraft = ""
        } catch {
            actionError = error.localizedDescription
        }
    }

    @discardableResult
    public func testDevinfoRemoteConnection() async -> TestResultState? {
        guard canViewSigningTab else { return nil }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let result = try await service.testDevinfoRemote(
                url: devinfoRemote.url,
                authKind: devinfoRemote.authKind,
                token: devinfoTokenDraft.isEmpty ? nil : devinfoTokenDraft
            )
            self.devinfoRemote.lastTest = result
            return result
        } catch {
            actionError = error.localizedDescription
            return nil
        }
    }

    public func formattedMirrorDriftLines(locale: GuildLocale) -> [String] {
        guard devinfoRemote.mirrorEnabled, !devinfoRemote.driftLines.isEmpty else { return [] }
        let team = devinfoRemote.mirrorTeam.isEmpty ? "release-managers" : devinfoRemote.mirrorTeam
        return devinfoRemote.driftLines.map { diff in
            MacL10n.string("devinfo.mirror.drift", locale: locale, args: [team, diff])
        }
    }

    // Guided Checklist Wizards (WP-194)

    public var activeChecklistRun: ChecklistRunItem? {
        guard let id = activeChecklistRunID else { return nil }
        return checklistRuns.first { $0.id == id }
    }

    @discardableResult
    public func startChecklistWizard(kind: Guildhall_V1_ChecklistKind, subject: String) async -> ChecklistRunItem? {
        guard canViewSigningTab else { return nil }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let run = try await service.startChecklist(kind: kind, subject: subject)
            checklistRuns.removeAll { $0.id == run.id }
            checklistRuns.insert(run, at: 0)
            activeChecklistRunID = run.id
            return run
        } catch {
            actionError = error.localizedDescription
            return nil
        }
    }

    public func resumeChecklistWizard(runID: String) async {
        guard canViewSigningTab else { return }
        do {
            let run = try await service.getChecklist(runID: runID)
            if let idx = checklistRuns.firstIndex(where: { $0.id == run.id }) {
                checklistRuns[idx] = run
            } else {
                checklistRuns.insert(run, at: 0)
            }
            activeChecklistRunID = run.id
        } catch {
            actionError = error.localizedDescription
        }
    }

    public func updateChecklistStep(
        runID: String,
        index: Int32,
        status: Guildhall_V1_ChecklistStepStatus,
        detail: String = ""
    ) async {
        guard canViewSigningTab else { return }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let updated = try await service.updateChecklistStep(runID: runID, index: index, status: status, detail: detail)
            if let idx = checklistRuns.firstIndex(where: { $0.id == updated.id }) {
                checklistRuns[idx] = updated
            }
        } catch {
            actionError = error.localizedDescription
        }
    }

    // MARK: - Tab 8: Budgets Logic (WP-199 Unlimited Default)

    public var visibleBudgets: [BudgetRowItem] {
        if isAdmin { return budgets }
        if isLeadOnly {
            let led = actorLedProjectIDs
            return budgets.filter { $0.scopeKind == "project" && led.contains($0.scopeID) }
        }
        return budgets.filter { $0.scopeKind == "member" && $0.scopeID == currentMemberID }
    }

    /// Returns any rendered budget warning/banner/wait keys for Tab 8.
    /// Per WP-199, this is STRICTLY EMPTY (`[]`) for every Unlimited (`capMicro == nil && capTokens == nil`) row,
    /// even when monthly spend is 10× normal usage!
    public func renderedBudgetWarningKeys() -> [String] {
        var keys: [String] = []
        for row in visibleBudgets {
            guard let cap = row.capMicro, cap > 0 else {
                // WP-199 invariant: ZERO budget.warn*, budget.banner*, budget.wait* elements when unlimited!
                continue
            }
            if row.spentMicro >= cap {
                keys.append("budget.limit.reached:\(row.id)")
            }
        }
        return keys
    }

    public func beginSetBudgetLimit(_ row: BudgetRowItem) {
        guard canEditBudgetRow(row) else { return }
        editingBudgetRow = row
        if let capMicro = row.capMicro {
            budgetLimitUnit = .currencyUSD
            budgetLimitInput = String(format: "%.2f", Double(capMicro) / 1_000_000.0)
        } else if let capTokens = row.capTokens {
            budgetLimitUnit = .tokens
            budgetLimitInput = String(capTokens)
        } else {
            budgetLimitUnit = .currencyUSD
            budgetLimitInput = ""
        }
        budgetValidationError = nil
    }

    public func requestSaveBudgetLimit(locale: GuildLocale = .en) {
        guard let row = editingBudgetRow, canEditBudgetRow(row) else { return }
        let trimmed = budgetLimitInput.trimmingCharacters(in: .whitespacesAndNewlines)
        let capMicro: Int64?
        let capTokens: Int64?
        let newDisplay: String

        switch budgetLimitUnit {
        case .currencyUSD:
            guard let dollars = Double(trimmed), dollars > 0 else {
                budgetValidationError = MacL10n.string("mac.p19.budgets.limitValidationError", locale: locale)
                return
            }
            capMicro = Int64((dollars * 1_000_000.0).rounded())
            capTokens = nil
            newDisplay = String(format: "$%.2f", dollars)
        case .tokens:
            guard let tokens = Int64(trimmed), tokens > 0 else {
                budgetValidationError = MacL10n.string("mac.p19.budgets.limitValidationError", locale: locale)
                return
            }
            capMicro = nil
            capTokens = tokens
            newDisplay = "\(tokens) tokens"
        }

        budgetValidationError = nil
        let oldDisplay = row.formattedCap(locale: locale)
        let confirmText = MacL10n.string(
            "mac.p19.policies.confirm.body",
            locale: locale,
            args: [row.displayName, oldDisplay, newDisplay, "setting.changed"]
        )
        pendingAuditedChange = PendingAuditedChange(
            fieldLabel: row.displayName,
            oldValue: oldDisplay,
            newValue: newDisplay,
            auditAction: "setting.changed",
            confirmationText: confirmText,
            kind: .budgetSet(scopeKind: row.scopeKind, scopeID: row.scopeID, period: row.period, capMicro: capMicro, capTokens: capTokens)
        )
    }

    public func requestRemoveBudgetLimit(_ row: BudgetRowItem, locale: GuildLocale = .en) {
        guard canEditBudgetRow(row), !row.isUnlimited else { return }
        let oldDisplay = row.formattedCap(locale: locale)
        let newDisplay = MacL10n.string("budget.unlimited", locale: locale)
        let confirmText = MacL10n.string(
            "mac.p19.policies.confirm.body",
            locale: locale,
            args: [row.displayName, oldDisplay, newDisplay, "setting.changed"]
        )
        pendingAuditedChange = PendingAuditedChange(
            fieldLabel: row.displayName,
            oldValue: oldDisplay,
            newValue: newDisplay,
            auditAction: "setting.changed",
            confirmationText: confirmText,
            kind: .budgetRemove(scopeKind: row.scopeKind, scopeID: row.scopeID, period: row.period)
        )
    }

    // MARK: - Unified Audited Change Confirmation Executor

    @discardableResult
    public func confirmPendingAuditedChange(locale: GuildLocale = .en) async -> Bool {
        guard let pending = pendingAuditedChange else { return false }
        isMutating = true
        actionError = nil
        defer { isMutating = false }

        do {
            switch pending.kind {
            case .mergeQueued(let enabled):
                self.policies = try await service.updateMergeQueuedPolicy(enabled: enabled, expectedVersion: policies.mergeQueuedVersion)

            case .activeTime(let enabled):
                self.policies = try await service.updateActiveTimeSetting(enabled: enabled, expectedVersion: policies.activeTimeVersion)
                appStore.activeTimeEnabled = enabled

            case .promptRetention(let days):
                self.policies = try await service.updatePromptRetentionSetting(days: days, expectedVersion: policies.promptRetentionVersion)
                self.promptRetentionInput = String(days)
                appStore.promptRetentionDays = days

            case .policyYAML(let yaml):
                self.policies = try await service.updatePolicyYAML(yaml: yaml, expectedVersion: policies.policyYAMLVersion)
                self.policyYAMLDraft = self.policies.policyYAML

            case .automationPolicy(let projectID, let maxAutonomyLevel, let approverRole, let killSwitchScope, let expectedVersion):
                self.policies = try await service.updateAutomationPolicy(
                    projectID: projectID,
                    maxAutonomyLevel: maxAutonomyLevel,
                    approverRole: approverRole,
                    killSwitchScope: killSwitchScope,
                    expectedVersion: expectedVersion
                )

            case .windowsSigningProvider(let kind):
                let updated = try await service.setWindowsSigningProvider(
                    kind: kind,
                    pfxPath: windowsPfxPathDraft,
                    thumbprint: windowsThumbprintDraft,
                    timestampURL: windowsTimestampURLDraft,
                    reason: "Changed Windows signing provider in P19",
                    expectedVersion: windowsSigning.version
                )
                self.windowsSigning = updated
                self.windowsProviderDraft = updated.provider
                let refreshed = try await service.loadSigningTab()
                self.credentialExpiries = refreshed.expiries

            case .budgetSet(let scopeKind, let scopeID, let period, let capMicro, let capTokens):
                let updated = try await service.saveBudget(scopeKind: scopeKind, scopeID: scopeID, period: period, capMicro: capMicro, capTokens: capTokens)
                upsertBudget(updated)
                editingBudgetRow = nil

            case .budgetRemove(let scopeKind, let scopeID, let period):
                let updated = try await service.saveBudget(scopeKind: scopeKind, scopeID: scopeID, period: period, capMicro: nil, capTokens: nil)
                upsertBudget(updated)
            }

            pendingAuditedChange = nil
            actionNotice = MacL10n.string("mac.p19.auditedSaved", locale: locale, args: [pending.auditAction])
            return true
        } catch {
            actionError = error.localizedDescription
            return false
        }
    }

    public func cancelPendingAuditedChange() {
        pendingAuditedChange = nil
    }

    private func upsertBudget(_ updated: BudgetRowItem) {
        if let idx = budgets.firstIndex(where: { $0.id == updated.id }) {
            budgets[idx] = updated
        } else {
            budgets.append(updated)
        }
    }
}
