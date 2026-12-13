// GuildHallMacTests — Comprehensive Acceptance Tests for WP-184 (macOS P19 People tabs UI)
// + WP-192 (Developer accounts & devinfo remote) + WP-193 (Windows signing provider)
// + WP-194 (Guided checklist wizards) + WP-198 (Merge queued messages) + WP-199 (Unlimited budgets default).

import Foundation
import GuildHallMacCore
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Testing

// MARK: - Test Helper

@MainActor
private func makeWP184AppStore(
    memberID: String = "mem_alice",
    memberName: String = "Alice",
    isOwner: Bool = false,
    roles: [RoleGrantRecord]? = nil,
    effectiveRoleNames: Set<String> = [Guildhall_V1_Role.admin.protoEnumName],
    projectIDs: [String] = ["alpha", "beta"],
    nowMs: Int64 = 1_796_083_200_000
) -> AppStore {
    let manualClock = ManualGuildClock(initialMs: nowMs)
    let clock = ServerOffsetClock(base: manualClock)
    let appStore = AppStore(hubURLString: "http://127.0.0.1:8480", clock: clock)
    let streamClient = StreamClient(
        config: StreamClientConfig(streamURL: URL(string: "ws://127.0.0.1:8480/stream")!, pingIntervalSeconds: 0),
        tokenProvider: { ("tok_wp184", "dev_wp184") }
    )
    let member = MemberRecord(
        id: memberID,
        name: memberName,
        status: Guildhall_V1_MemberStatus.active.protoEnumName,
        roles: roles ?? effectiveRoleNames.map {
            RoleGrantRecord(memberID: memberID, role: $0, scope: "all", grantID: "\(memberID)|\($0)|all")
        },
        projectIDs: projectIDs,
        isOwner: isOwner
    )
    appStore.attachSharedSessionForTesting(
        member: member,
        isOwner: isOwner,
        roles: effectiveRoleNames,
        privacy: PrivacyRecord(currentVersion: 1, ackedVersion: 1),
        streamClient: streamClient
    )
    appStore.hubStatusStore.updateConnectionState(.connected(bootID: "boot_wp184", serverTimeMs: nowMs))
    appStore.projectStore.replaceProjects([
        ProjectRecord(id: "alpha", name: "Project Alpha", stage: "Phase 1", defaultBackend: "claude_code"),
        ProjectRecord(id: "beta", name: "Project Beta", stage: "Phase 1", defaultBackend: "codex"),
    ])
    return appStore
}

// MARK: - Suite 1: P19 Structure, Tab Order & Bilingual Hygiene

@Suite("WP-184 P19 Tab Structure & Bilingual Hygiene")
struct WP184StructureAndHygieneTests {
    @Test("Page title, 8 V6 tabs in exact order, zero zh-CN, zero hardcoded 01:00/05:00, zero budget.warn*/banner*/wait* keys")
    func p19TitleTabOrderAndL10nHygiene() {
        #expect(MacL10n.string("mac.p19.title", locale: .en) == "People, accounts and policies")
        #expect(MacL10n.string("mac.p19.title", locale: .zhHans) == "人员、账号与策略")

        let expectedOrder: [(AdminPeopleTab, String, String)] = [
            (.members, "Members", "成员"),
            (.roles, "Roles", "角色"),
            (.onduty, "On-duty", "值班"),
            (.handovers, "Handovers", "交接"),
            (.policies, "Policies", "策略"),
            (.providers, "Providers and models", "服务商与模型"),
            (.signing, "Developer info and signing", "开发者信息与签名"),
            (.budgets, "Budgets", "预算"),
        ]
        #expect(AdminPeopleTab.allCases.count == 8)
        for (idx, item) in expectedOrder.enumerated() {
            #expect(AdminPeopleTab.allCases[idx] == item.0)
            #expect(MacL10n.string(item.0.titleKey, locale: .en) == item.1)
            #expect(MacL10n.string(item.0.titleKey, locale: .zhHans) == item.2)
        }

        // Verify ALL MacL10n supplement keys have zero zh-CN, zero 01:00/05:00, and zero budget.warn*/banner*/wait* keys.
        for key in MacL10n.supplementKeys {
            #expect(!key.hasPrefix("budget.warn"))
            #expect(!key.hasPrefix("budget.banner"))
            #expect(!key.hasPrefix("budget.wait"))
            if let entry = MacL10n.supplementEntry(for: key) {
                #expect(!entry.en.isEmpty)
                #expect(!entry.zhHans.isEmpty)
                #expect(!entry.en.contains("zh-CN"))
                #expect(!entry.zhHans.contains("zh-CN"))
                #expect(!entry.en.contains("01:00") && !entry.en.contains("05:00"))
                #expect(!entry.zhHans.contains("01:00") && !entry.zhHans.contains("05:00"))
            }
        }
    }
}

// MARK: - Suite 2: WP-184 Acceptance (a)–(d) Members, Roles, Who Can Do What, Deactivate -> Handovers

@Suite("WP-184 Acceptance (a)-(d): Members, Roles, Effective Permissions & Handovers")
struct WP184MembersRolesHandoversTests {
    @Test("WP-184 (a): Admin adds member from Feishu search -> Invited -> fake sign-in -> Active (en & zh-Hans)")
    @MainActor
    func addMemberFromFeishuSearchInvitedToActive() async throws {
        let store = makeWP184AppStore(memberID: "mem_alice", memberName: "Alice", effectiveRoleNames: [Guildhall_V1_Role.admin.protoEnumName])
        let fake = FakeAdminPeopleServiceClient()
        let vm = AdminPeopleViewModel(appStore: store, initialTab: .members, service: fake, skeletonDelayNs: 0)

        await vm.loadTab(.members, locale: .en)
        #expect(!vm.members.isEmpty)

        // Search fake Feishu directory by email/name
        vm.addMemberFeishuQuery = "lin@example.org"
        await vm.searchFeishuCandidates()
        let cand = try #require(vm.feishuCandidates.first(where: { $0.openID == "ou_lin" }))
        vm.selectedFeishuCandidate = cand
        vm.addMemberSelectedRoles = [.developer]
        vm.addMemberSelectedProjects = ["alpha"]
        vm.addMemberSendInvite = true

        let provisioned = try #require(await vm.submitAddMember())
        #expect(provisioned.status == Guildhall_V1_MemberStatus.invited.protoEnumName)
        #expect(MacL10n.string(vm.memberStatusLabelKey(provisioned.status), locale: .en) == "Invited")
        #expect(MacL10n.string(vm.memberStatusLabelKey(provisioned.status), locale: .zhHans) == "已邀请")

        // Simulate member signing in via Feishu -> transitions to Active!
        await fake.simulateMemberSignIn(memberID: provisioned.id)
        await vm.loadTab(.members, locale: .en)
        let activeRow = try #require(vm.members.first(where: { $0.id == provisioned.id }))
        #expect(activeRow.status == Guildhall_V1_MemberStatus.active.protoEnumName)
        #expect(MacL10n.string(vm.memberStatusLabelKey(activeRow.status), locale: .en) == "Active")
        #expect(MacL10n.string(vm.memberStatusLabelKey(activeRow.status), locale: .zhHans) == "已启用")

        // Audit row recorded
        let audit = try await fake.listAudit(limit: 50)
        #expect(audit.contains(where: { $0.action == "member.provisioned" && $0.target == provisioned.id }))
    }

    @Test("WP-184 (b): Admin Grant dialog NEVER offers admin/executive/super_admin; super_admin grant waits for second super_admin")
    @MainActor
    func grantDialogCeilingAndTwoPersonSuperAdminApproval() async throws {
        let fake = FakeAdminPeopleServiceClient()

        // 1. Regular admin ceiling check
        let adminStore = makeWP184AppStore(memberID: "mem_alice", memberName: "Alice", effectiveRoleNames: [Guildhall_V1_Role.admin.protoEnumName])
        let adminVM = AdminPeopleViewModel(appStore: adminStore, initialTab: .roles, service: fake, skeletonDelayNs: 0)
        await adminVM.loadTab(.roles, locale: .en)

        #expect(!adminVM.actorGrantableRoles.contains(.admin))
        #expect(!adminVM.actorGrantableRoles.contains(.executive))
        #expect(!adminVM.actorGrantableRoles.contains(.superAdmin))
        #expect(adminVM.actorGrantableRoles.contains(.developer))
        #expect(adminVM.actorGrantableRoles.contains(.lead))
        #expect(adminVM.actorGrantableRoles.contains(.releaseManager))
        #expect(adminVM.isOwner == false)

        // Attempting to force-grant super_admin as regular admin is rejected
        adminVM.grantTargetMemberID = "mem_dev"
        adminVM.grantSelectedRole = .superAdmin
        adminVM.grantScopeValue = "all"
        adminVM.grantReason = "Escalation test"
        let denied = await adminVM.submitGrantRole(locale: .en)
        #expect(denied == nil)
        #expect(adminVM.grantValidationError != nil)

        // 2. Super admin (Wei, owner) grants super_admin -> enters two-person waiting state
        let weiStore = makeWP184AppStore(memberID: "mem_wei", memberName: "Wei", isOwner: true, effectiveRoleNames: [Guildhall_V1_Role.superAdmin.protoEnumName])
        let weiVM = AdminPeopleViewModel(appStore: weiStore, initialTab: .roles, service: fake, skeletonDelayNs: 0)
        await weiVM.loadTab(.roles, locale: .en)

        #expect(weiVM.isOwner == true)
        #expect(weiVM.actorGrantableRoles.contains(.superAdmin))
        #expect(weiVM.eligibleOwnershipTargets.contains(where: { $0.id == "mem_bob" }))

        weiVM.grantTargetMemberID = "mem_alice"
        weiVM.grantSelectedRole = .superAdmin
        weiVM.grantScopeValue = "all"
        weiVM.grantReason = "Promote Alice to super_admin"
        let outcome = try #require(await weiVM.submitGrantRole(locale: .en))
        #expect(outcome.grant == nil)
        let pending = try #require(outcome.twoPersonPending)
        #expect(pending.state == .pending)
        #expect(MacL10n.string("mac.p19.roles.waitingSecondSuperAdmin", locale: .en) == "Waiting for a second super admin")
        #expect(MacL10n.string("mac.p19.roles.waitingSecondSuperAdmin", locale: .zhHans) == "等待第二位超级管理员")

        // Self-confirm by Wei MUST fail!
        let selfAttempt = await weiVM.confirmTwoPerson(requestID: pending.id, locale: .en)
        #expect(selfAttempt == nil)
        #expect(weiVM.actionError == MacL10n.string("admin.roles.selfConfirm", locale: .en))

        // 3. Second super_admin (Bob) in another session approves -> grant lands!
        let bobStore = makeWP184AppStore(memberID: "mem_bob", memberName: "Bob", effectiveRoleNames: [Guildhall_V1_Role.superAdmin.protoEnumName])
        let bobVM = AdminPeopleViewModel(appStore: bobStore, initialTab: .roles, service: fake, skeletonDelayNs: 0)
        await bobVM.loadTab(.roles, locale: .en)
        #expect(bobVM.pendingTwoPerson.contains(where: { $0.id == pending.id }))

        let confirmed = try #require(await bobVM.confirmTwoPerson(requestID: pending.id, locale: .en))
        #expect(confirmed.state == .done)
        #expect(bobVM.pendingTwoPerson.isEmpty)
        #expect(bobVM.roleGrants.contains(where: { $0.memberID == "mem_alice" && $0.role == Guildhall_V1_Role.superAdmin.protoEnumName }))

        let audit = try await fake.listAudit(limit: 50)
        #expect(audit.contains(where: { $0.action == "two_person.confirmed" && $0.target == pending.id }))
    }

    @Test("WP-184 (c): Who can do what for developer shows terminal.takeover Allowed with source grant, admin.hub Not allowed, and Copy as CSV")
    @MainActor
    func whoCanDoWhatMatrixAndCSVExport() async throws {
        let store = makeWP184AppStore(memberID: "mem_alice", memberName: "Alice", effectiveRoleNames: [Guildhall_V1_Role.admin.protoEnumName])
        let fake = FakeAdminPeopleServiceClient()
        let vm = AdminPeopleViewModel(appStore: store, initialTab: .roles, service: fake, skeletonDelayNs: 0)

        await vm.loadTab(.roles, locale: .en)
        vm.rolesSubTab = .matrix
        vm.matrixMemberID = "mem_dev"
        vm.matrixScope = "project:alpha"
        await vm.loadEffectivePermissions()

        // terminal.takeover -> Allowed with formatted source grant
        let takeover = try #require(vm.effectivePermissionRow(for: "terminal.takeover"))
        #expect(takeover.allowed == true)
        let sourceEN = takeover.formattedSourceGrant(locale: .en)
        let sourceZH = takeover.formattedSourceGrant(locale: .zhHans)
        #expect(sourceEN == "from developer · project:alpha · granted by Wei on 2026-12-01")
        #expect(sourceZH.contains("开发者") && sourceZH.contains("project:alpha") && sourceZH.contains("Wei") && sourceZH.contains("2026-12-01"))

        // admin.hub (canonical hub.operate) -> Not allowed
        let adminHub = try #require(vm.effectivePermissionRow(for: "admin.hub"))
        #expect(adminHub.permissionID == "hub.operate")
        #expect(adminHub.shorthandAlias == "admin.hub")
        #expect(adminHub.allowed == false)

        // CSV export works in both en and zh-Hans
        let csvEN = vm.effectivePermissionsCSV(locale: .en)
        let csvZH = vm.effectivePermissionsCSV(locale: .zhHans)
        #expect(csvEN.hasPrefix("permission_id,name,scope,allowed,source_grant\n"))
        #expect(csvEN.contains("terminal.takeover"))
        #expect(csvEN.contains("Allowed"))
        #expect(csvEN.contains("hub.operate"))
        #expect(csvEN.contains("Not allowed"))
        #expect(csvZH.contains("允许") && csvZH.contains("不允许"))
    }

    @Test("WP-184 (d): Deactivate shows exact confirmation text (en & zh-Hans), opens Handovers tab, enforces role-filtered Reassign and super_admin-only Waive")
    @MainActor
    func deactivateConfirmationNavigatesToHandoversAndResolvesItems() async throws {
        let adminStore = makeWP184AppStore(memberID: "mem_alice", memberName: "Alice", effectiveRoleNames: [Guildhall_V1_Role.admin.protoEnumName])
        let fake = FakeAdminPeopleServiceClient()
        let vm = AdminPeopleViewModel(appStore: adminStore, initialTab: .members, service: fake, skeletonDelayNs: 0)
        await vm.loadTab(.members, locale: .en)

        let devon = try #require(vm.members.first(where: { $0.id == "mem_dev" }))
        let confirmEN = vm.deactivateConfirmationText(for: devon, locale: .en)
        let confirmZH = vm.deactivateConfirmationText(for: devon, locale: .zhHans)
        #expect(confirmEN == "Deactivate Devon? Their devices are signed out now, their locks are released after the lease, their queued messages and jobs stop, and a handover checklist starts. Their shared history stays; their private threads stay private.")
        #expect(confirmZH == "停用 Devon？其设备将立即退出登录，锁将在租约到期后释放，排队中的消息和任务将停止，并开始交接清单。其共享记录保留；其私有线程仍保持私有。")

        // Begin deactivate, wrong name fails, exact name succeeds & opens Handovers tab!
        vm.beginDeactivateMember(devon)
        vm.deactivateConfirmNameInput = "Wrong"
        #expect(await vm.confirmDeactivateMember(locale: .en) == nil)
        #expect(vm.deactivateValidationError != nil)

        vm.deactivateConfirmNameInput = "Devon"
        vm.deactivateReasonInput = "Left team"
        let outcome = try #require(await vm.confirmDeactivateMember(locale: .en))
        #expect(outcome.member.status == Guildhall_V1_MemberStatus.deactivated.protoEnumName)
        #expect(vm.selectedTab == .handovers)
        #expect(vm.selectedHandoverID == outcome.handoverID)

        let handover = try #require(vm.selectedHandover)
        #expect(handover.items.count == 3)
        #expect(handover.progressText(locale: .en) == "0 of 3 done")
        #expect(handover.progressText(locale: .zhHans) == "已完成 0 / 3 项")

        // Role-filtered Reassign picker: devinfo_recipient MUST ONLY offer release_manager / owner (Wei), NEVER Devon or Mei!
        let devinfoItem = try #require(handover.items.first(where: { $0.kind == .devinfoRecipient }))
        let eligibleRM = vm.eligibleReassignMembers(for: devinfoItem, in: handover)
        #expect(eligibleRM.contains(where: { $0.id == "mem_wei" }))
        #expect(!eligibleRM.contains(where: { $0.id == "mem_dev" }))
        #expect(!eligibleRM.contains(where: { $0.id == "mem_lead" }))

        // Regular admin CANNOT waive!
        let waivedByAdmin = await vm.waiveHandoverItem(devinfoItem, note: "Admin waiver attempt", locale: .en)
        #expect(waivedByAdmin == false)

        // Reassign automation item & close lock item as admin
        let autoItem = try #require(handover.items.first(where: { $0.kind == .automation }))
        let lockItem = try #require(handover.items.first(where: { $0.kind == .lock }))
        await vm.reassignHandoverItem(autoItem, toMemberID: "mem_lead")
        await vm.closeHandoverItem(lockItem)

        // Super admin waives the final item with required note -> handover completes & becomes read-only!
        let weiStore = makeWP184AppStore(memberID: "mem_wei", memberName: "Wei", isOwner: true, effectiveRoleNames: [Guildhall_V1_Role.superAdmin.protoEnumName])
        let weiVM = AdminPeopleViewModel(appStore: weiStore, initialTab: .handovers, service: fake, skeletonDelayNs: 0)
        await weiVM.loadTab(.handovers, locale: .en)

        // Empty note refused even for super_admin
        #expect(await weiVM.waiveHandoverItem(devinfoItem, note: "   ", locale: .en) == false)
        #expect(await weiVM.waiveHandoverItem(devinfoItem, note: "Recipient already removed manually", locale: .en) == true)

        let completed = try #require(weiVM.selectedHandover)
        #expect(completed.isCompleted == true)
        #expect(completed.progressText(locale: .en) == "3 of 3 done")

        let audit = try await fake.listAudit(limit: 50)
        #expect(audit.contains(where: { $0.action == "member.deactivated" }))
        #expect(audit.contains(where: { $0.action == "handover.completed" }))
    }
}

// MARK: - Suite 3: WP-184 Acceptance (e)–(g) On-duty, 4 Mandatory States, Policies & Audit

@Suite("WP-184 Acceptance (e)-(g): On-duty, Policies (WP-198), 4 States & Audit")
struct WP184OnDutyPoliciesAndStatesTests {
    @Test("WP-184 (e): Overlapping primary slots show field error; routing summary text matches catalog (en & zh-Hans); Send test alert works")
    @MainActor
    func onDutyOverlapFieldErrorRoutingSummaryAndTestAlert() async throws {
        let store = makeWP184AppStore()
        let fake = FakeAdminPeopleServiceClient()
        let vm = AdminPeopleViewModel(appStore: store, initialTab: .onduty, service: fake, skeletonDelayNs: 0)
        await vm.loadTab(.onduty, locale: .en)

        // Exact routing summary in both languages
        #expect(vm.routingSummaryText(locale: .en) == "Critical alerts go to the primary, then the backup after 10 minutes, then all admins after 10 more. Warnings wait 30 minutes before the backup.")
        #expect(vm.routingSummaryText(locale: .zhHans) == "严重告警先发给主值班，10 分钟后发给副值班，再过 10 分钟发给所有管理员。警告在 30 分钟后发给副值班。")

        // Custom roster with overlapping primary slots MUST fail validation with field error!
        let t0: Int64 = 1_796_083_200_000
        vm.onDutyDraft.rotation = .custom
        vm.onDutySlotsDraft = [
            OnDutySlotItem(id: "s1", memberID: "mem_alice", memberName: "Alice", kind: .primary, startsAtMs: t0, endsAtMs: t0 + 4 * 86_400_000),
            OnDutySlotItem(id: "s2", memberID: "mem_bob", memberName: "Bob", kind: .primary, startsAtMs: t0 + 2 * 86_400_000, endsAtMs: t0 + 7 * 86_400_000),
        ]
        let savedOverlap = await vm.saveOnDutyRoster(locale: .en)
        #expect(savedOverlap == false)
        #expect(vm.onDutyFieldErrors.contains(where: { $0.field == "slots" && $0.reason == "overlapping_primary" }))

        // Fix overlap -> save succeeds and writes audit row!
        vm.onDutySlotsDraft[1].startsAtMs = t0 + 4 * 86_400_000
        let savedClean = await vm.saveOnDutyRoster(locale: .en)
        #expect(savedClean == true)
        #expect(vm.onDutyFieldErrors.isEmpty)

        let testAlert = try #require(await vm.sendOnDutyTestAlert(locale: .en))
        #expect(!testAlert.routedToName.isEmpty)

        let audit = try await fake.listAudit(limit: 50)
        #expect(audit.contains(where: { $0.action == "onduty.roster_saved" }))
        #expect(audit.contains(where: { $0.action == "onduty.test_alert" }))
    }

    @Test("WP-184 (f): Every tab renders Empty, Loading skeleton (>150ms), Error (unavailable + Retry + Copy details), and Read-only states")
    @MainActor
    func allFourStatesAcrossEveryTab() async throws {
        // 1. Empty state across empty hub
        let adminStore = makeWP184AppStore(memberID: "mem_wei", memberName: "Wei", isOwner: true, effectiveRoleNames: [Guildhall_V1_Role.superAdmin.protoEnumName])
        let emptyFake = FakeAdminPeopleServiceClient(empty: true)
        let emptyProvidersFake = FakeProvidersServiceClient(accounts: [], bindings: [])
        let emptyVM = AdminPeopleViewModel(appStore: adminStore, service: emptyFake, providersService: emptyProvidersFake, skeletonDelayNs: 0)
        await emptyVM.loadVisibleTabs(locale: .en)
        for tab in emptyVM.visibleTabs {
            #expect(emptyVM.isTabEmpty(tab) == true)
        }
        #expect(MacL10n.string("members.empty", locale: .en) == "No members yet. Add the first one from Feishu.")
        #expect(MacL10n.string("members.empty", locale: .zhHans) == "还没有成员。请从飞书添加第一位成员。")
        #expect(MacL10n.string("onduty.empty", locale: .en) == "No on-duty roster yet. Alerts go to all admins until you add one.")
        #expect(MacL10n.string("onduty.empty", locale: .zhHans) == "尚未设置值班表。在添加之前，告警将发送给所有管理员。")
        #expect(MacL10n.string("handovers.empty", locale: .en) == "No handovers. One starts automatically when you deactivate a member.")
        #expect(MacL10n.string("handovers.empty", locale: .zhHans) == "暂无交接。停用成员时会自动开始交接。")

        // 2. Loading skeleton state after delay on slowed fakehub (default skeletonDelayNs is 150 ms)
        let defaultDelayVM = AdminPeopleViewModel(appStore: adminStore, service: emptyFake)
        #expect(defaultDelayVM.skeletonDelayNs == 150_000_000)
        let slowFake = FakeAdminPeopleServiceClient()
        await slowFake.setSimulatedDelay(ns: 70_000_000)
        let slowVM = AdminPeopleViewModel(appStore: adminStore, service: slowFake, skeletonDelayNs: 20_000_000)
        let loadTask = Task { await slowVM.loadTab(.members, locale: .en) }
        try await Task.sleep(nanoseconds: 40_000_000)
        #expect(slowVM.tabStates[.members] == .loading(showSkeleton: true))
        await loadTask.value
        #expect(slowVM.tabStates[.members] == .loaded)

        // 3. Error state (`unavailable`) with Retry + Copy details on ALL 8 tabs
        let errFake = FakeAdminPeopleServiceClient()
        await errFake.setSimulatedUnavailable(tabs: Set(AdminPeopleTab.allCases))
        let errVM = AdminPeopleViewModel(appStore: adminStore, service: errFake, skeletonDelayNs: 0)
        await errVM.loadVisibleTabs(locale: .en)
        for tab in errVM.visibleTabs {
            let msg = try #require(errVM.formattedErrorMessage(for: tab, locale: .en))
            let details = try #require(errVM.errorDetails(for: tab))
            #expect(msg.contains("Could not load"))
            #expect(details.contains(tab.rawValue))
        }
        // Retry recovers once backend is healthy
        await errFake.setSimulatedUnavailable(tabs: [])
        await errVM.loadTab(.members, locale: .en)
        #expect(errVM.tabStates[.members] == .loaded)

        // 4. Read-only state for non-admin developer (own row & grants only) and project-scoped lead
        let devStore = makeWP184AppStore(memberID: "mem_dev", memberName: "Devon", effectiveRoleNames: [Guildhall_V1_Role.developer.protoEnumName], projectIDs: ["alpha"])
        let populatedFake = FakeAdminPeopleServiceClient()
        let devVM = AdminPeopleViewModel(appStore: devStore, service: populatedFake, skeletonDelayNs: 0)
        await devVM.loadTab(.members, locale: .en)
        await devVM.loadTab(.roles, locale: .en)
        #expect(devVM.isTabReadOnly(.members) == true)
        #expect(devVM.isTabReadOnly(.roles) == true)
        #expect(devVM.isTabReadOnly(.onduty) == true)
        #expect(devVM.isTabReadOnly(.handovers) == true)
        #expect(devVM.isTabReadOnly(.policies) == true)
        #expect(devVM.visibleMembers.map(\.id) == ["mem_dev"])
        #expect(devVM.visibleRoleGrants.allSatisfy { $0.memberID == "mem_dev" })

        let leadStore = makeWP184AppStore(
            memberID: "mem_lead",
            memberName: "Mei",
            roles: [RoleGrantRecord(memberID: "mem_lead", role: Guildhall_V1_Role.lead.protoEnumName, scope: "project:alpha", grantID: "mem_lead|lead|project:alpha")],
            effectiveRoleNames: [Guildhall_V1_Role.lead.protoEnumName],
            projectIDs: ["alpha"]
        )
        let leadVM = AdminPeopleViewModel(appStore: leadStore, service: populatedFake, skeletonDelayNs: 0)
        await leadVM.loadTab(.members, locale: .en)
        #expect(leadVM.isTabReadOnly(.members) == true)
        #expect(leadVM.visibleMembers.contains(where: { $0.id == "mem_dev" }))
        #expect(leadVM.visibleMembers.contains(where: { $0.id == "mem_lead" }))
    }

    @Test("WP-184 (g) & WP-198: Policies switches, prompt retention range, privacy notice publish, YAML editor, old/new confirmations & audit rows")
    @MainActor
    func policiesAuditedSavesAndWP198MergeQueued() async throws {
        let weiStore = makeWP184AppStore(memberID: "mem_wei", memberName: "Wei", isOwner: true, effectiveRoleNames: [Guildhall_V1_Role.superAdmin.protoEnumName])
        let fake = FakeAdminPeopleServiceClient()
        let vm = AdminPeopleViewModel(appStore: weiStore, initialTab: .policies, service: fake, skeletonDelayNs: 0)
        await vm.loadTab(.policies, locale: .en)

        // WP-198 defaults off + exact bilingual help text
        #expect(vm.policies.mergeQueuedSameSender == false)
        #expect(MacL10n.string("mac.p19.policies.mergeQueued.help", locale: .en) == "Off: each queued message starts its own turn. On: consecutive queued messages from one person become one turn, in order.")
        #expect(MacL10n.string("mac.p19.policies.mergeQueued.help", locale: .zhHans) == "关闭：每条排队消息各自开始一轮。开启：同一人的连续排队消息合并为一轮，并保持顺序。")
        #expect(vm.policies.activeTimeEnabled == true)
        #expect(vm.policies.promptRetentionDays == 180)
        #expect(TwoPersonActionPolicySpec.compiledCatalog.count == 9)

        // Toggle Merge queued -> confirmation names old (Off) & new (On) -> audited policy.updated
        vm.requestToggleMergeQueued(true, locale: .en)
        let mergeConfirm = try #require(vm.pendingAuditedChange)
        #expect(mergeConfirm.oldValue == "Off" && mergeConfirm.newValue == "On")
        #expect(mergeConfirm.confirmationText.contains("Off") && mergeConfirm.confirmationText.contains("On"))
        #expect(await vm.confirmPendingAuditedChange(locale: .en) == true)
        #expect(vm.policies.mergeQueuedSameSender == true)

        // Prompt retention out-of-range refused; valid 90 shows old/new confirmation and syncs AppStore
        vm.promptRetentionInput = "15"
        vm.requestSavePromptRetention(locale: .en)
        #expect(vm.promptRetentionError != nil)
        vm.promptRetentionInput = "90"
        vm.requestSavePromptRetention(locale: .en)
        let retConfirm = try #require(vm.pendingAuditedChange)
        #expect(retConfirm.oldValue == "180 days" && retConfirm.newValue == "90 days")
        #expect(await vm.confirmPendingAuditedChange(locale: .en) == true)
        #expect(vm.policies.promptRetentionDays == 90)
        #expect(weiStore.promptRetentionDays == 90)

        // Publish new privacy notice version (EN + ZH required)
        vm.publishNoticeEN = "Updated v2 English privacy notice text for all team members."
        vm.publishNoticeZH = "更新后的第 2 版简体中文隐私说明正文。"
        #expect(await vm.submitPublishPrivacyNotice(locale: .en) == true)
        #expect(vm.policies.privacyNoticeVersions.first?.version == 2)

        // Super admin edits policy YAML
        vm.policyYAMLDraft = "schema_version: 1\nsettings:\n  turn:\n    queue:\n      merge_same_sender: true\n"
        vm.requestSavePolicyYAML(locale: .en)
        #expect(await vm.confirmPendingAuditedChange(locale: .en) == true)

        let audit = try await fake.listAudit(limit: 50)
        #expect(audit.contains(where: { $0.action == "policy.updated" && $0.target == "turn.queue.merge_same_sender" }))
        #expect(audit.contains(where: { $0.action == "setting.changed" && $0.target == "privacy.prompt_retention_days" }))
        #expect(audit.contains(where: { $0.action == "privacy.published" && $0.target == "v2" }))
        #expect(audit.contains(where: { $0.action == "policy.updated" && $0.target == "policy.yaml" }))
    }
}

// MARK: - Suite 4: WP-192, WP-193, WP-194 Developer Accounts, Windows Signing, Devinfo & Checklist Wizards

@Suite("WP-192, WP-193 & WP-194 Developer Info, Windows Signing & Guided Checklist Wizards")
struct WP192To194SigningAndWizardsTests {
    @Test("WP-192 (e): Developer info tab is strictly hidden for developer and visible for release_manager/admin/super_admin")
    @MainActor
    func signingTabRoleGating() async {
        for hiddenRole in [Guildhall_V1_Role.member, .builder, .developer, .lead, .executive] {
            let store = makeWP184AppStore(effectiveRoleNames: [hiddenRole.protoEnumName])
            let vm = AdminPeopleViewModel(appStore: store, initialTab: .signing, service: FakeAdminPeopleServiceClient(), skeletonDelayNs: 0)
            #expect(vm.canViewSigningTab == false)
            #expect(!vm.visibleTabs.contains(.signing))
            #expect(vm.selectedTab == .members)
        }

        for allowedRole in [Guildhall_V1_Role.releaseManager, .admin, .superAdmin] {
            let store = makeWP184AppStore(effectiveRoleNames: [allowedRole.protoEnumName])
            let vm = AdminPeopleViewModel(appStore: store, initialTab: .signing, service: FakeAdminPeopleServiceClient(), skeletonDelayNs: 0)
            #expect(vm.canViewSigningTab == true)
            #expect(vm.visibleTabs.contains(.signing))
            #expect(vm.selectedTab == .signing)
        }
    }

    @Test("WP-192: Confirm disabled until Check access passes; failed check keeps Confirm disabled; Play internal testing blocked until confirmed; Devinfo 6 checks & mirror drift")
    @MainActor
    func developerAccountsChecksConfirmAndDevinfoRemote() async throws {
        let store = makeWP184AppStore(memberID: "mem_wei", memberName: "Wei", isOwner: true, effectiveRoleNames: [Guildhall_V1_Role.releaseManager.protoEnumName, Guildhall_V1_Role.superAdmin.protoEnumName])
        let fake = FakeAdminPeopleServiceClient()
        let vm = AdminPeopleViewModel(appStore: store, initialTab: .signing, service: fake, skeletonDelayNs: 0)
        await vm.loadTab(.signing, locale: .en)

        // 1. Apple: Save -> "Saved, not checked", Confirm disabled!
        vm.appleAccount.teamID = "ABCDE12345"
        vm.appleAccount.accountHolderName = "Wei"
        vm.appleAccount.accountHolderAppleID = "wei@example.com"
        vm.appleAccount.ascAPIKeyPath = "apple/asc/ci-app-manager.p8.sops"
        await vm.saveAppleAccount()
        #expect(vm.appleAccount.status == .configured)
        #expect(vm.appleAccount.canConfirm == false)
        #expect(vm.developerAccountStatusText(status: vm.appleAccount.status, confirmedBy: nil, confirmedAtMs: nil, lastCheckError: nil, locale: .en) == "Saved, not checked")
        #expect(vm.developerAccountStatusText(status: vm.appleAccount.status, confirmedBy: nil, confirmedAtMs: nil, lastCheckError: nil, locale: .zhHans) == "已保存，未检查")

        // Failing check keeps Confirm disabled and shows failure reason
        await fake.setFailDeveloperCheck(reason: "401 key revoked")
        await vm.checkAppleAccount()
        #expect(vm.appleAccount.status == .failed)
        #expect(vm.appleAccount.canConfirm == false)
        let failedStatusText = vm.developerAccountStatusText(
            status: vm.appleAccount.status,
            confirmedBy: nil,
            confirmedAtMs: nil,
            lastCheckError: vm.appleAccount.lastCheck?.summary,
            locale: .en
        )
        #expect(failedStatusText.contains("401 key revoked"))

        // Passing check enables Confirm -> Confirm succeeds!
        await fake.setFailDeveloperCheck(reason: nil)
        await vm.checkAppleAccount()
        #expect(vm.appleAccount.canConfirm == true)
        await vm.confirmAppleAccount()
        #expect(vm.appleAccount.status == .confirmed)

        // 2. Google Play: internal testing blocked until confirmed!
        vm.googlePlayAccount.developerAccountID = "play_123456"
        vm.googlePlayAccount.accountOwner = "Wei"
        vm.googlePlayAccount.serviceAccountPath = "android/play/ci.json.sops"
        await vm.saveGooglePlayAccount()
        #expect(await vm.setPlayInternalTesting(true, locale: .en) == false)
        #expect(vm.playInternalFieldError != nil)
        #expect(vm.googlePlayAccount.playInternalEnabled == false)

        await vm.checkGooglePlayAccount()
        await vm.confirmGooglePlayAccount()
        #expect(vm.googlePlayAccount.status == .confirmed)
        #expect(await vm.setPlayInternalTesting(true, locale: .en) == true)
        #expect(vm.googlePlayAccount.playInternalEnabled == true)

        // 3. Devinfo 6-check Test connection & GitHub team mirror drift
        let testRes = try #require(await vm.testDevinfoRemoteConnection())
        #expect(testRes.checks.count == 6)
        #expect(testRes.state == Guildhall_V1_TestState.passed.protoEnumName)

        await fake.setSimulatedMirrorDrift(team: "release-managers", diff: "+@extra-user")
        await vm.loadTab(.signing, locale: .en)
        let driftEN = vm.formattedMirrorDriftLines(locale: .en)
        let driftZH = vm.formattedMirrorDriftLines(locale: .zhHans)
        #expect(driftEN.first == "GitHub team release-managers differs from the release managers in Guild Hall: +@extra-user. Nothing was changed.")
        #expect(driftZH.first == "GitHub 团队 release-managers 与百工坊中的发布负责人不一致：+@extra-user。未做任何更改。")

        // 4. Maintenance: Use latest devinfo & Start signing maintenance
        await vm.useLatestDevinfo()
        #expect(vm.signingMaintenance.pinCommitSHA == "f0e1d2c3b4a59999")
        await vm.startSigningMaintenance()
        #expect(vm.signingMaintenance.pendingMaintenance != nil)
    }

    @Test("WP-193 & WP-194: Windows external unselectable, informational expiry, change confirmation, and Guided Checklist Wizards")
    @MainActor
    func windowsSigningProviderAndChecklistWizards() async throws {
        let store = makeWP184AppStore(memberID: "mem_wei", memberName: "Wei", isOwner: true, effectiveRoleNames: [Guildhall_V1_Role.releaseManager.protoEnumName, Guildhall_V1_Role.superAdmin.protoEnumName])
        let fake = FakeAdminPeopleServiceClient()
        let vm = AdminPeopleViewModel(appStore: store, initialTab: .signing, service: fake, skeletonDelayNs: 0)
        await vm.loadTab(.signing, locale: .en)

        // External provider MUST be listed and unselectable
        #expect(AdminPeopleViewModel.allWindowsProvidersInOrder.contains(.external))
        #expect(AdminPeopleViewModel.isWindowsProviderSelectable(.external) == false)
        #expect(MacL10n.string("mac.p19.signing.windows.provider.external", locale: .en) == "External signing service (not available yet)")
        #expect(MacL10n.string("mac.p19.signing.windows.provider.external", locale: .zhHans) == "外部签名服务（暂不可用）")

        // Default `none` has informational expiry ("No production certificate configured") and Test signing returns "Nothing to sign"
        #expect(vm.windowsSigning.provider == .none)
        let winExpiry = try #require(vm.credentialExpiries.first(where: { $0.platform == .windows }))
        #expect(winExpiry.level == .informational)
        let testNone = try #require(await vm.runTestWindowsSigning())
        #expect(testNone.summary == "Nothing to sign: builds are Unsigned")

        // Switching provider asks exact confirmation text and writes signing.windows_provider_changed audit row
        vm.requestWindowsProviderChange(.selfSignedTest, locale: .en)
        let winConfirm = try #require(vm.pendingAuditedChange)
        #expect(winConfirm.confirmationText == "Windows builds from now on will be Test-signed, internal only. Continue?")
        #expect(await vm.confirmPendingAuditedChange(locale: .en) == true)
        #expect(vm.windowsSigning.provider == .selfSignedTest)

        // Create test certificate
        await vm.createWindowsTestCertificate()
        #expect(vm.windowsSigning.testCertPRState != nil)

        // WP-194 Guided Checklist Wizards: Add app, Add RM (mirror off -> skipped), Remove RM (last RM -> two-person)
        let addAppRun = try #require(await vm.startChecklistWizard(kind: .addApp, subject: "demo"))
        #expect(addAppRun.steps.contains(where: { $0.status == .done }))
        #expect(addAppRun.steps.contains(where: { $0.status == .running }))
        #expect(addAppRun.steps.contains(where: { $0.status == .todo }))
        #expect(addAppRun.steps.contains(where: { $0.command.contains("devinfo app new demo") }))
        #expect(addAppRun.steps.contains(where: { $0.command.contains("devinfo verify --repo guild-devinfo --strict") }))

        let addRMRun = try #require(await vm.startChecklistWizard(kind: .addReleaseManager, subject: "mem_bob"))
        #expect(addRMRun.steps.contains(where: { $0.key == "github_team_mirror" && $0.status == .skipped }))
        #expect(MacL10n.string("checklist.status.skipped", locale: .en) == "Skipped")
        #expect(MacL10n.string("checklist.status.skipped", locale: .zhHans) == "已跳过")

        let removeRMRun = try #require(await vm.startChecklistWizard(kind: .removeReleaseManager, subject: "mem_wei"))
        #expect(removeRMRun.requiresTwoPersonLastRM == true)
        #expect(removeRMRun.steps.contains(where: { $0.command.contains("devinfo recipients update --remove rm-mem_wei") }))

        // Resuming an earlier run & marking manual step done works
        await vm.resumeChecklistWizard(runID: addAppRun.id)
        #expect(vm.activeChecklistRunID == addAppRun.id)
        await vm.updateChecklistStep(runID: addAppRun.id, index: 4, status: .done, detail: "Package succeeded")
        #expect(vm.activeChecklistRun?.steps.first(where: { $0.index == 4 })?.status == .done)

        let audit = try await fake.listAudit(limit: 50)
        #expect(audit.contains(where: { $0.action == "signing.windows_provider_changed" }))
        #expect(audit.contains(where: { $0.action == "checklist.started" }))
    }
}

// MARK: - Suite 5: WP-199 Budgets Unlimited Default Everywhere

@Suite("WP-199 Budgets Unlimited Default & Zero Warnings at 10x Usage")
struct WP199BudgetsUnlimitedTests {
    @Test("WP-199: Fresh hub reads Unlimited across all 4 scopes; at 10x usage ZERO budget.warn/banner/wait elements render while spend stays visible; Set/Remove limit & lead project scoping")
    @MainActor
    func budgetsUnlimitedAt10xUsageSetRemoveAndLeadScoping() async throws {
        let adminStore = makeWP184AppStore()
        let fake = FakeAdminPeopleServiceClient()
        // Simulate 10x monthly usage ($50,000 spent!) with NO limits set.
        await fake.setSimulatedSpendAllBudgets(spentMicro: 50_000_000_000)

        let vm = AdminPeopleViewModel(appStore: adminStore, initialTab: .budgets, service: fake, skeletonDelayNs: 0)
        await vm.loadTab(.budgets, locale: .en)

        #expect(vm.visibleBudgets.count == 5)
        for row in vm.visibleBudgets {
            #expect(row.isUnlimited == true)
            #expect(row.capMicro == nil)
            #expect(row.formattedCap(locale: .en) == "Unlimited")
            #expect(row.formattedCap(locale: .zhHans) == "不限")
            // Monthly spend MUST still display!
            #expect(row.formattedSpendUSD == "$50000.00")
        }

        // CRITICAL WP-199 INVARIANT: ZERO budget.warn*, budget.banner*, budget.wait* elements at 10x usage!
        let renderedWarnings = vm.renderedBudgetWarningKeys()
        #expect(renderedWarnings.isEmpty)
        #expect(!renderedWarnings.contains(where: { $0.hasPrefix("budget.warn") || $0.hasPrefix("budget.banner") || $0.hasPrefix("budget.wait") }))

        // Set a limit on Project Alpha -> rejects 0/-5 -> accepts 250.00 with old/new confirmation -> writes setting.changed
        let alphaRow = try #require(vm.visibleBudgets.first(where: { $0.scopeKind == "project" && $0.scopeID == "alpha" }))
        vm.beginSetBudgetLimit(alphaRow)
        vm.budgetLimitInput = "0"
        vm.requestSaveBudgetLimit(locale: .en)
        #expect(vm.budgetValidationError != nil)

        vm.budgetLimitInput = "250.00"
        vm.requestSaveBudgetLimit(locale: .en)
        let setConfirm = try #require(vm.pendingAuditedChange)
        #expect(setConfirm.oldValue == "Unlimited" && setConfirm.newValue == "$250.00")
        #expect(await vm.confirmPendingAuditedChange(locale: .en) == true)

        let updatedAlpha = try #require(vm.visibleBudgets.first(where: { $0.scopeID == "alpha" }))
        #expect(updatedAlpha.isUnlimited == false)
        #expect(updatedAlpha.formattedCap(locale: .en) == "$250.00")

        // Remove limit -> returns to Unlimited ("不限") and writes setting.changed
        vm.requestRemoveBudgetLimit(updatedAlpha, locale: .en)
        let removeConfirm = try #require(vm.pendingAuditedChange)
        #expect(removeConfirm.oldValue == "$250.00" && removeConfirm.newValue == "Unlimited")
        #expect(await vm.confirmPendingAuditedChange(locale: .en) == true)

        let restoredAlpha = try #require(vm.visibleBudgets.first(where: { $0.scopeID == "alpha" }))
        #expect(restoredAlpha.isUnlimited == true)
        #expect(restoredAlpha.formattedCap(locale: .zhHans) == "不限")

        // Lead sees & edits ONLY their own projects (alpha, NOT org/beta/member/thread)
        let leadStore = makeWP184AppStore(
            memberID: "mem_lead",
            memberName: "Mei",
            roles: [RoleGrantRecord(memberID: "mem_lead", role: Guildhall_V1_Role.lead.protoEnumName, scope: "project:alpha", grantID: "mem_lead|lead|project:alpha")],
            effectiveRoleNames: [Guildhall_V1_Role.lead.protoEnumName],
            projectIDs: ["alpha"]
        )
        let leadVM = AdminPeopleViewModel(appStore: leadStore, initialTab: .budgets, service: fake, skeletonDelayNs: 0)
        await leadVM.loadTab(.budgets, locale: .en)
        #expect(leadVM.visibleBudgets.count == 1)
        #expect(leadVM.visibleBudgets[0].scopeKind == "project" && leadVM.visibleBudgets[0].scopeID == "alpha")
        #expect(leadVM.canEditBudgetRow(leadVM.visibleBudgets[0]) == true)

        let audit = try await fake.listAudit(limit: 50)
        #expect(audit.filter { $0.action == "setting.changed" && $0.target == "budget:project:alpha" }.count == 2)
    }
}
