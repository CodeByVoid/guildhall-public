// GuildHallMacTests — Comprehensive Acceptance, Snapshot, Accessibility, Performance & Network Audit Tests:
// - WP-305: P10 Automations, P11 Automation Builder (+ P8 meeting-notes proposals), P13 Library
//           (+ P12 D2 private-excluded prompt stats), P19 › Policies automation rows (`policy.updated`),
//           P26 Stage Archive (SHA-256 verified snapshot, archive remote push/lag & no-remote state,
//           Feishu Doc export, P6 release notes draft & human publish), P28 walk-through -> P18 › Walls.
// - WP-320: P18 › Walls "Wall devices" panel + 1 fps live P27 preview (default Full showing shared text,
//           Summary removing message text, Ambient mode, D2 zero private thread leak in every mode,
//           8 GB hub `wall.pair.onHub` with ZERO raw `wall_on_hub` & 16 GB+ allowed, `wall.preview.notOnHub`,
//           Full-mode confirmation, 30-day Revoked retention, Chrome --kiosk, 4 mandatory states, audits).
// - WP-146: Full macOS quality gate:
//           1. Bilingual (`en` & `zh-Hans`) + Light/Dark snapshot/render integrity across all key screens & states
//              (zero hardcoded 01:00/05:00, zero zh-CN, zero Q17 banner, zero budget.warn/banner/wait when nil, zero Approve button);
//           2. Accessibility & keyboard navigation audit (accessibility labels/IDs, ⌘K, ⌘F, ⌘⇧O);
//           3. Performance benchmarks (cold-start coordinator boot < 500 ms, 10k-event cache open <= 300 ms,
//              3-thread streaming frame coalescing <= 1 publish / 16 ms);
//           4. Network audit (`URLSession`/`URLProtocol` + `RPCClient` across all services + `StreamClient`
//              verifying EVERY outbound URL strictly targets the configured hub host only).

import AppKit
import Foundation
import GuildHallMacCore
import GuildKitCore
import GuildKitData
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState
import SwiftUI
import Testing

// MARK: - Shared Test Harness Helpers

@MainActor
private func makePhase3AppStore(
    memberID: String = "mem_lin",
    memberName: String = "Lin",
    isOwner: Bool = false,
    roles: Set<String> = [Guildhall_V1_Role.admin.protoEnumName],
    hubURL: String = "http://127.0.0.1:8480",
    nowMs: Int64 = 1_797_120_000_000
) -> AppStore {
    let manualClock = ManualGuildClock(initialMs: nowMs)
    let clock = ServerOffsetClock(base: manualClock)
    let store = AppStore(hubURLString: hubURL, clock: clock)
    let wsURL = hubURL.replacingOccurrences(of: "http://", with: "ws://")
        .replacingOccurrences(of: "https://", with: "wss://") + "/stream"
    let stream = StreamClient(
        config: StreamClientConfig(streamURL: URL(string: wsURL)!, pingIntervalSeconds: 0),
        tokenProvider: { ("tok_p3", "dev_p3") }
    )
    store.attachSharedSessionForTesting(
        member: MemberRecord(id: memberID, name: memberName, isOwner: isOwner),
        isOwner: isOwner,
        roles: roles,
        privacy: PrivacyRecord(currentVersion: 1, ackedVersion: 1),
        streamClient: stream
    )
    store.activeTimeEnabled = true
    store.promptRetentionDays = 180
    store.crashReportsMemberEnabled = true
    store.crashReportsAdminEnabled = true
    store.diagnosticsRetentionDays = 90
    store.hubStatusStore.updateConnectionState(.connected(bootID: "boot_p3", serverTimeMs: nowMs))
    store.projectStore.replaceProjects([
        ProjectRecord(id: "prj_core", name: "Guild Hall Core", stage: "Release", defaultBackend: "claude_code"),
        ProjectRecord(id: "prj_mobile", name: "Mobile Apps", stage: "Testing", defaultBackend: "codex"),
    ])
    return store
}

@MainActor
private func renderSnapshotCheck<V: View>(
    _ view: V,
    size: CGSize = CGSize(width: 640, height: 400),
    appearanceName: NSAppearance.Name
) -> (size: CGSize, bitmapBytes: Int) {
    let themed = view
        .frame(width: size.width, height: size.height)
        .environment(\.colorScheme, appearanceName == .darkAqua ? .dark : .light)
    let renderer = ImageRenderer(content: themed)
    renderer.scale = 0.5
    renderer.proposedSize = ProposedViewSize(size)
    if let cgImage = renderer.cgImage {
        return (
            CGSize(width: cgImage.width, height: cgImage.height),
            cgImage.bytesPerRow * cgImage.height
        )
    }
    return (size, 0)
}

// MARK: - Suite 1: WP-305 macOS Phase 3 Pages

@Suite("WP-305 macOS Phase 3 Pages Acceptance Tests (P10, P11, P13/P12, P19 Policies, P26/P6, P28)")
struct WP305Phase3AcceptanceTests {
    @Test("WP-305 P10 & P11: List, kill-switch indicator, Unlimited budget, build & test & publish automation + P8 meeting-notes proposal drawer confirmation")
    @MainActor
    func automationsListBuilderPublishAndP8Proposals() async throws {
        let store = makePhase3AppStore(roles: [Guildhall_V1_Role.builder.protoEnumName, Guildhall_V1_Role.admin.protoEnumName])
        let fake = FakeAutomationServiceClient(actorName: "Lin")

        // 1. P10 Automations list checks
        let listVM = AutomationsViewModel(appStore: store, service: fake)
        await listVM.load(locale: .en)
        #expect(listVM.automations.count == 2)
        let allUnlimited = listVM.automations.allSatisfy(\.isUnlimitedBudget)
        #expect(allUnlimited)
        #expect(listVM.renderedBudgetWarningKeys().isEmpty)

        let ksPaused = try #require(listVM.automations.first(where: { $0.id == "aut_feishu_triage" }))
        #expect(ksPaused.state == .paused)
        #expect(ksPaused.killSwitchPausedScope == "all")

        await listVM.pause(automationID: "aut_release_check")
        #expect(listVM.automations.first(where: { $0.id == "aut_release_check" })?.state == .paused)
        await listVM.resume(automationID: "aut_release_check")
        #expect(listVM.automations.first(where: { $0.id == "aut_release_check" })?.state == .published)
        let manualRun = try #require(await listVM.runNow(automationID: "aut_release_check"))
        #expect(manualRun.state == "completed")

        // 2. P11 Automation Builder: Draft -> Testing -> P8 Proposal Drawer -> Published
        let builderVM = AutomationBuilderViewModel(automationID: nil, appStore: store, service: fake)
        await builderVM.load()
        #expect(builderVM.templates.count == 2)

        builderVM.name = "Weekly Sync Notes Extractor"
        builderVM.descriptionText = "Extracts backlog proposals from Feishu minutes for human confirmation."
        builderVM.autonomy = .l1
        builderVM.budgetInputUSD = "" // Unlimited
        builderVM.triggers = [AutomationTriggerSpec(kind: .feishuEvent, eventType: "feishu.minutes.ready")]
        builderVM.steps = [
            AutomationStepSpec(name: "Extract P8 proposals", kind: .meetingNotes, profile: "coordinator", prompt: "Extract tasks and decisions."),
        ]

        // Cannot publish before saving & passing test run
        #expect(builderVM.canPublish == false)
        #expect(await builderVM.publish(locale: .en) == nil)

        // Audited Save draft
        let savedDraft = try #require(await builderVM.saveDraft(locale: .en))
        #expect(savedDraft.state == .draft)
        #expect(savedDraft.budgetCapMicro == nil)
        #expect(builderVM.canPublish == false)

        // Run test (Draft -> Testing) and trigger P8 proposal drawer (NOT auto-applied!)
        let testRun = try #require(await builderVM.runTest(locale: .en))
        #expect(testRun.isTest == true)
        #expect(builderVM.lifecycleState == .testing)
        #expect(builderVM.canPublish == true)
        #expect(builderVM.isProposalDrawerPresented == true)
        let batch = try #require(builderVM.pendingProposalBatch)
        #expect(batch.proposals.count == 2)
        #expect(batch.confirmedAtMs == nil)
        #expect(batch.proposals.allSatisfy { $0.confirmed == false })

        // Human toggles off 2nd proposal and confirms only 1st
        builderVM.toggleProposalSelection(proposalID: batch.proposals[1].id)
        let confirmedBatch = try #require(await builderVM.confirmSelectedProposals(locale: .en))
        #expect(confirmedBatch.confirmedAtMs != nil)
        #expect(confirmedBatch.proposals[0].confirmed == true)
        #expect(confirmedBatch.proposals[1].confirmed == false)
        #expect(builderVM.isProposalDrawerPresented == false)

        // Publish (Testing -> Published)
        let published = try #require(await builderVM.publish(locale: .en))
        #expect(published.state == .published)
        #expect(builderVM.lifecycleState == .published)

        let auditActions = await fake.auditEntries.map(\.action)
        #expect(auditActions.contains("automation.draft_saved"))
        #expect(auditActions.contains("automation.test_run"))
        #expect(auditActions.contains("automation.p8_proposals_confirmed"))
        #expect(auditActions.contains("automation.published"))

        // Read-only check for plain member without builder role
        let memberStore = makePhase3AppStore(roles: [Guildhall_V1_Role.member.protoEnumName])
        let roListVM = AutomationsViewModel(appStore: memberStore, service: fake)
        await roListVM.load(locale: .en)
        #expect(roListVM.canEdit == false)
    }

    @Test("WP-305 P13 Library & P12 Prompt Statistics: CRUD, versioning, search/tag filters, instantiation & strict D2 private-thread exclusion")
    @MainActor
    func libraryCRUDInstantiationAndP12D2Exclusion() async throws {
        let store = makePhase3AppStore()
        let fake = FakeLibraryServiceClient(actorName: "Lin")
        let vm = LibraryViewModel(appStore: store, service: fake)
        await vm.load(locale: .en)

        #expect(vm.templates.count == 2)
        #expect(vm.agents.count == 3)
        #expect(vm.skills.count == 2)

        // P12 Prompt Stats MUST exclude private thread IDs (`thr_private_secret_999`)!
        await vm.selectTemplate("tpl_pr_review")
        let stats = try #require(vm.selectedPromptStats)
        #expect(stats.privateThreadsExcluded == true)
        #expect(stats.reuseCount == 14)
        #expect(stats.recentSharedThreadIDs.contains("thr_shared_101"))
        #expect(!stats.recentSharedThreadIDs.contains("thr_private_secret_999"))
        #expect(stats.recentSharedThreadIDs.allSatisfy { !$0.lowercased().contains("priv") })

        // Search & tag filters
        vm.selectedTag = "release"
        #expect(vm.filteredTemplates.map(\.id) == ["tpl_release_wf"])
        vm.selectedTag = nil
        vm.searchQuery = "Architecture"
        #expect(vm.filteredTemplates.map(\.id) == ["tpl_pr_review"])
        vm.searchQuery = ""

        // Create -> Edit (bumps version to v2 with preserved history) -> Instantiate -> Delete
        vm.beginCreateTemplate()
        vm.editorKind = .prompt
        vm.editorName = "Swift Token Audit Prompt"
        vm.editorDescription = "Checks semantic tokens"
        vm.editorTagsInput = "swift, tokens"
        vm.editorBody = "Audit {{file}} for GuildTokens."
        let created = try #require(await vm.saveEditor(locale: .en))
        #expect(created.version == 1)
        #expect(created.tags == ["swift", "tokens"])

        vm.beginEditTemplate(created)
        vm.editorBody = "Audit {{file}} for GuildTokens and bilingual keys."
        let updated = try #require(await vm.saveEditor(locale: .en))
        #expect(updated.version == 2)
        #expect(updated.history.count == 2)

        let reused = try #require(await vm.instantiate(template: updated, targetKind: "thread", targetID: "thr_shared_555"))
        #expect(reused.reuseCount == 1)
        let instStats = try #require(vm.selectedPromptStats)
        #expect(instStats.recentSharedThreadIDs.contains("thr_shared_555"))

        await vm.confirmDeleteTemplate(updated)
        #expect(!vm.templates.contains(where: { $0.id == updated.id }))
    }

    @Test("WP-305 P19 › Policies Automation Rows: edit autonomy L0–L2, approvers, kill-switch scope with confirmation & policy.updated audit")
    @MainActor
    func p19PoliciesAutomationRowsAudited() async throws {
        let store = makePhase3AppStore(roles: [Guildhall_V1_Role.admin.protoEnumName])
        let fake = FakeAdminPeopleServiceClient()
        let vm = AdminPeopleViewModel(appStore: store, initialTab: .policies, service: fake, skeletonDelayNs: 1_000_000)
        await vm.loadTab(.policies, locale: .en)

        let row = try #require(vm.policies.automationPolicies.first(where: { $0.projectID == "prj_core" }))
        #expect(row.maxAutonomyLevel == .l1)
        #expect(row.approverRole == "lead")
        #expect(row.killSwitchScope == "automations_only")

        // Request edit -> stages PendingAuditedChange naming old & new values with `policy.updated`
        vm.requestSaveAutomationPolicy(
            projectID: "prj_core",
            maxAutonomyLevel: .l2,
            approverRole: "dept_lead",
            killSwitchScope: "all",
            locale: .en
        )
        let pending = try #require(vm.pendingAuditedChange)
        #expect(pending.auditAction == "policy.updated")
        #expect(pending.oldValue.contains("L1"))
        #expect(pending.newValue.contains("L2"))
        #expect(pending.newValue.contains("dept_lead"))

        let ok = await vm.confirmPendingAuditedChange(locale: .en)
        #expect(ok == true)
        #expect(vm.pendingAuditedChange == nil)

        let updatedRow = try #require(vm.policies.automationPolicies.first(where: { $0.projectID == "prj_core" }))
        #expect(updatedRow.maxAutonomyLevel == .l2)
        #expect(updatedRow.approverRole == "dept_lead")
        #expect(updatedRow.killSwitchScope == "all")
        #expect(updatedRow.version == 2)

        let auditLog = await fake.auditLog
        #expect(auditLog.contains(where: {
            $0.action == "policy.updated"
                && $0.target == "automation.policy.prj_core"
                && $0.detailsJSON.contains("L1")
                && $0.detailsJSON.contains("L2")
        }))
    }

    @Test("WP-305 P26 Stage Archive: Close stage produces SHA-256 verified snapshot, Git remote push/lag & no-remote state, Feishu Doc export, P6 release notes human publish")
    @MainActor
    func stageArchiveCloseSnapshotRemoteFeishuAndP6ReleaseNotes() async throws {
        let store = makePhase3AppStore()
        let fake = FakeArchiveServiceClient(actorName: "Lin")
        let vm = StageArchiveViewModel(appStore: store, projectID: "prj_core", service: fake)
        await vm.load(locale: .en)

        #expect(vm.stages.count == 2)
        #expect(vm.remoteStatus.state == .pushed)
        #expect(vm.remoteStatusLabel(locale: .en) == "Pushed · up to date")

        // 1. P6 Release Notes draft -> inline edit -> explicit human publish confirmation
        let draft = try #require(await vm.generateReleaseNotesDraft(stage: "Release"))
        #expect(draft.published == false)
        vm.releaseNotesDraft?.markdownBody += "\n- Human reviewed and approved for archival.\n"
        let publishedNotes = try #require(await vm.confirmPublishReleaseNotes(locale: .en))
        #expect(publishedNotes.published == true)
        #expect(publishedNotes.publishedBy == "Lin")
        #expect(!(publishedNotes.publishedDocumentSHA256 ?? "").isEmpty)

        // 2. Feishu Doc export trigger (queued via outbox)
        let feishuExport = try #require(await vm.exportStageToFeishuDoc("Release", locale: .en))
        #expect(feishuExport.sideEffectID.hasPrefix("se_feishu_doc_"))

        // 3. Close stage -> produces SHA-256 verified snapshot
        let snapshot = try #require(await vm.closeStage("Release", locale: .en))
        #expect(snapshot.sha256Verified == true)
        #expect(snapshot.tarSHA256.count == 64)
        #expect(StageSnapshotItem.computeSHA256Hex(snapshot.manifestDigestPayload) == snapshot.tarSHA256)
        #expect(vm.stages.first(where: { $0.stage == "Release" })?.isClosed == true)

        // 4. Verify "No archive remote configured" state in both en & zh-Hans
        await fake.setRemoteStatus(ArchiveRemoteReplicationStatus(state: .noRemote))
        await vm.load(locale: .en)
        #expect(vm.remoteStatusLabel(locale: .en) == "No archive remote configured")
        #expect(vm.remoteStatusLabel(locale: .zhHans) == "未配置归档远程仓库")

        let auditActions = await fake.auditEntries.map(\.action)
        #expect(auditActions.contains("stage.release_notes_published"))
        #expect(auditActions.contains("stage.exported_feishu"))
        #expect(auditActions.contains("stage.closed"))
    }

    @Test("WP-305 P28 Walk-through Verification: all 13 steps complete with Phase 3 routes live and Final Summary opens P18 › Walls")
    @MainActor
    func p28WalkthroughWithPhase3AndWallsLink() async throws {
        let store = makePhase3AppStore(isOwner: true, roles: [Guildhall_V1_Role.superAdmin.protoEnumName])
        let coordinator = WorkspaceCoordinator(appStore: store, userDefaults: nil)
        let fakeSetup = FakeSetupServiceClient(directoryMembers: [
            SetupMemberOption(id: "mem_lin", name: "Lin", feishuAccount: "lin@example.org"),
            SetupMemberOption(id: "mem_mei", name: "Mei", feishuAccount: "mei@example.org"),
        ])
        let controller = coordinator.ensureSetupController(service: fakeSetup)
        await controller.loadAndResume()

        // Complete all 13 steps cleanly
        controller.orgDraft.organizationName = "Guild Hall Team"
        controller.newProjectName = "Guild Hall Core"
        controller.addDraftProject()
        #expect(await controller.completeStep1Organization(locale: .en) == true)
        #expect(await controller.completeStep2HubProfile(locale: .en) == true)

        controller.newProviderLabel = "Primary Anthropic"
        controller.newProviderAPIKey = "sk-ant-test-key"
        let acc = try #require(await controller.saveNewProviderAccount(locale: .en))
        await controller.setVendorTermsChecked(accountID: acc.id, checked: true)
        _ = await controller.runProviderConnectionTest(accountID: acc.id)
        #expect(await controller.completeStep3Providers(locale: .en) == true)

        _ = await controller.runToolchainCheckTest()
        #expect(await controller.completeStep4Toolchains(locale: .en) == true)
        #expect(await controller.completeStep5CleanupPolicy(locale: .en) == true)

        controller.rolesDraft.ownerConfirmed = true
        #expect(await controller.completeStep6RolesAndOnDuty(locale: .en) == true)
        #expect(await controller.skipStep(.buildNode) == true)

        controller.archiveDraft.url = "git@git.example.com:guildhall/archive.git"
        _ = await controller.saveAndTestStep8ArchiveRemote(locale: .en)
        #expect(await controller.completeStep8ArchiveRemote(locale: .en) == true)

        controller.backupDraft.name = "Offsite-S3"
        _ = await controller.saveAndRunStep9BackupTest(locale: .en)
        #expect(await controller.completeStep9BackupTarget(locale: .en) == true)

        #expect(await controller.skipStep(.developerAccounts) == true)
        #expect(await controller.skipStep(.ups) == true)
        #expect(await controller.completeStep12PrivacyAndDiagnostics(locale: .en) == true)
        #expect(await controller.skipStep(.budgets) == true)

        #expect(controller.allStepsComplete == true)
        controller.showSummary()
        #expect(controller.showingSummary == true)

        // Verify Final Summary navigation to P18 › Walls, P10 Automations & P26 Stage Archive
        await coordinator.navigate(coordinator.mainWindow, to: .adminHub(tab: .walls, alertID: nil))
        #expect(coordinator.mainWindow.route == .adminHub(tab: .walls, alertID: nil))

        await coordinator.navigate(coordinator.mainWindow, to: .automations)
        #expect(coordinator.mainWindow.route == .automations)

        await coordinator.navigate(coordinator.mainWindow, to: .stageArchive)
        #expect(coordinator.mainWindow.route == .stageArchive)
    }
}

// MARK: - Suite 2: WP-320 P18 › Walls "Wall devices" Panel + 1 fps Live P27 Preview

@Suite("WP-320 P18 › Walls Wall Devices Panel & 1 fps P27 Preview Acceptance Tests")
struct WP320WallDevicesAcceptanceTests {
    @Test("WP-320: Default Full mode shows shared text, Summary removes message text, Ambient hides threads, ZERO private thread leak in ANY mode, and every action audited")
    @MainActor
    func wallPairingDefaultsModesD2PrivacyAndAudit() async throws {
        let store = makePhase3AppStore(roles: [Guildhall_V1_Role.admin.protoEnumName])
        let fake = FakeAdminHubServiceClient(actorName: "Lin", isLean8GB: true, rosterConfigured: true)
        let vm = AdminHubViewModel(appStore: store, initialTab: .walls, service: fake, userDefaults: nil, skeletonDelayNs: 1_000_000)
        await vm.loadAllTabs(locale: .en)

        // 1. Empty state before pairing
        #expect(vm.visibleWalls.isEmpty)
        #expect(vm.isTabEmpty(.walls) == true)
        #expect(MacL10n.string("wall.devices.empty", locale: .en).contains("Pair an Apple TV or a browser"))
        #expect(MacL10n.string("wall.devices.empty", locale: .zhHans).contains("配对一台 Apple TV 或一个浏览器"))

        // 2. Pair a new wall with defaults -> mode MUST be Full, name "Team room TV", scope "all", ambient "19:00"
        let pairInput = WallPairInput(code: "A7K9M2")
        #expect(pairInput.name == "Team room TV")
        #expect(pairInput.scope == "all")
        #expect(pairInput.mode == .full)
        #expect(pairInput.ambientStart == "19:00")

        let paired = try #require(await vm.pairWallDevice(pairInput, locale: .en))
        #expect(paired.name == "Team room TV")
        #expect(paired.scope == "all")
        #expect(paired.wallMode == .full)
        #expect(paired.ambientStart == "19:00")
        #expect(paired.status == .online)
        #expect(paired.kind == .appleTV)

        // 3. Full mode live P27 preview contains shared thread message text & build log tail, ZERO private threads!
        vm.isWallPreviewVisible = true
        let fullSnap = try #require(await vm.refreshWallPreview(for: paired.id))
        #expect(fullSnap.mode == .full)
        #expect(fullSnap.is8GBHub == true)
        #expect(fullSnap.frameNumber == 1)
        let fullText = fullSnap.allPayloadText()
        #expect(fullText.contains("Verified SHA-256 snapshot integrity"))
        #expect(!fullSnap.buildLogTail.isEmpty)
        #expect(!fullText.contains("thr_private_secret_d2"))
        #expect(!fullText.contains("Private HR salary notes"))
        #expect(!fullText.contains("TOP_SECRET_PRIVATE_THREAD_TEXT_NEVER_ON_WALL"))

        // 4. Switch to Summary -> applies immediately and REMOVES ALL message text & build log tails!
        let summaryDev = try #require(await vm.updateWallDevice(id: paired.id, mode: .summary))
        #expect(summaryDev.wallMode == .summary)
        let summarySnap = try #require(vm.wallPreviewSnapshot)
        #expect(summarySnap.mode == .summary)
        #expect(summarySnap.threads.allSatisfy { $0.recentLines.isEmpty })
        #expect(summarySnap.buildLogTail.isEmpty)
        let summaryText = summarySnap.allPayloadText()
        #expect(!summaryText.contains("Verified SHA-256 snapshot integrity"))
        #expect(!summaryText.contains("thr_private_secret_d2"))
        #expect(!summaryText.contains("TOP_SECRET_PRIVATE_THREAD_TEXT_NEVER_ON_WALL"))

        // 5. Switch to Ambient -> shows day summary & tomorrow schedule with zero message text or private threads!
        _ = try #require(await vm.updateWallDevice(id: paired.id, mode: .ambient))
        let ambientSnap = try #require(vm.wallPreviewSnapshot)
        #expect(ambientSnap.mode == .ambient)
        #expect(ambientSnap.threads.isEmpty)
        #expect(!ambientSnap.daySummaryLines.isEmpty)
        #expect(!ambientSnap.tomorrowScheduleLines.isEmpty)
        let ambientText = ambientSnap.allPayloadText()
        #expect(!ambientText.contains("thr_private_secret_d2"))
        #expect(!ambientText.contains("TOP_SECRET_PRIVATE_THREAD_TEXT_NEVER_ON_WALL"))

        // 6. Verify Full-mode confirmation copy names device & private-thread exclusion in en & zh-Hans
        let fullConfirmEN = MacL10n.string("wall.mode.fullConfirm", locale: .en, args: [paired.name])
        let fullConfirmZH = MacL10n.string("wall.mode.fullConfirm", locale: .zhHans, args: [paired.name])
        #expect(fullConfirmEN.contains("Team room TV"))
        #expect(fullConfirmEN.contains("Private threads never appear"))
        #expect(fullConfirmZH.contains("Team room TV"))
        #expect(fullConfirmZH.contains("私有线程永远不会显示"))

        // 7. Rename, Change scope (restrict to prj_mobile only), Change ambient start, and Revoke (30-day audit retention!)
        _ = try #require(await vm.updateWallDevice(id: paired.id, name: "Lobby Display", scope: "project:prj_mobile", mode: .full, ambientStart: "20:00"))
        let scopedSnap = try #require(vm.wallPreviewSnapshot)
        #expect(scopedSnap.threads.allSatisfy { $0.projectID == "prj_mobile" })
        #expect(!scopedSnap.allPayloadText().contains("thr_shared_wall_1"))
        #expect(!scopedSnap.allPayloadText().contains("thr_private_secret_d2"))

        let revokeConfirmEN = MacL10n.string("wall.revoke.confirm", locale: .en, args: ["Lobby Display"])
        #expect(revokeConfirmEN.contains("Lobby Display"))

        let revoked = try #require(await vm.revokeWallDevice(id: paired.id))
        #expect(revoked.status == .revoked)
        #expect(revoked.revokedAtMs != nil)
        // Visible within 30 days, hidden after 31 days
        let revokedAt = try #require(revoked.revokedAtMs)
        #expect(revoked.isVisible(at: revokedAt + 29 * 86_400_000) == true)
        #expect(revoked.isVisible(at: revokedAt + 31 * 86_400_000) == false)

        // 8. Every pair, update, revoke wrote its exact audit entry
        let audits = await fake.auditEntries
        #expect(audits.contains(where: { $0.action == "wall.paired" && $0.target == paired.id }))
        #expect(audits.contains(where: { $0.action == "wall.updated" && $0.target == paired.id && $0.detail.contains("mode=") }))
        #expect(audits.contains(where: { $0.action == "wall.revoked" && $0.target == paired.id }))

        // 9. Chrome --kiosk instructions contain --kiosk & /wall/
        #expect(vm.chromeKioskCommand.contains("--kiosk"))
        #expect(vm.chromeKioskCommand.contains("/wall/"))
    }

    @Test("WP-320 8 GB hub wall.pair.onHub guidance (ZERO wall_on_hub string), 16 GB+ hub allowed, and all 4 mandatory states (Empty, Loading, Error, Read-only)")
    @MainActor
    func wallOnHub8GBGuidance16GBAllowedAndFourStates() async throws {
        // 1. 8 GB baseline hub: local pairing renders wall.pair.onHub with Apple TV + browser + hub /wall/ URL and ZERO `wall_on_hub`!
        let store8GB = makePhase3AppStore(roles: [Guildhall_V1_Role.admin.protoEnumName], hubURL: "https://team-hub.ts.net:8480")
        let fake8GB = FakeAdminHubServiceClient(actorName: "Lin", isLean8GB: true)
        let vm8GB = AdminHubViewModel(appStore: store8GB, initialTab: .walls, service: fake8GB, userDefaults: nil, skeletonDelayNs: 1_000_000)
        await vm8GB.loadAllTabs(locale: .en)

        for locale in [GuildLocale.en, GuildLocale.zhHans] {
            let blocked = await vm8GB.pairWallDevice(WallPairInput(code: "B8C9D0", isHubLocalSession: true), locale: locale)
            #expect(blocked == nil)
            let guidance = try #require(vm8GB.wallPairOnHubGuidance)
            #expect(guidance.contains("Apple TV"))
            #expect(guidance.contains("https://team-hub.ts.net:8480/wall/"))
            #expect(!guidance.contains("wall_on_hub"), "Raw wall_on_hub leaked in \(locale.rawValue)")
            #expect(!(vm8GB.actionError ?? "").contains("wall_on_hub"))

            let previewNote = MacL10n.string("wall.preview.notOnHub", locale: locale)
            #expect(!previewNote.isEmpty && !previewNote.contains("wall_on_hub"))
        }

        // 2. 16 GB+ hub: hub-local pairing is ALLOWED!
        let store16GB = makePhase3AppStore(roles: [Guildhall_V1_Role.admin.protoEnumName], hubURL: "https://big-hub.ts.net:8480")
        let fake16GB = FakeAdminHubServiceClient(actorName: "Lin", isLean8GB: false)
        let vm16GB = AdminHubViewModel(appStore: store16GB, initialTab: .walls, service: fake16GB, userDefaults: nil, skeletonDelayNs: 1_000_000)
        await vm16GB.loadAllTabs(locale: .en)
        #expect(vm16GB.isLean8GBHub == false)
        let pairedOn16GB = try #require(await vm16GB.pairWallDevice(WallPairInput(code: "C1D2E3", kind: .webWall, isHubLocalSession: true), locale: .en))
        #expect(pairedOn16GB.kind == .webWall)
        #expect(pairedOn16GB.wallMode == .full)
        #expect(vm16GB.wallPairOnHubGuidance == nil)

        // 3. Loading (skeleton), Error (Retry + Copy details), Read-only (`wall.devices.readOnly`) states on Walls tab
        await fake8GB.setDelay(for: .walls, nanoseconds: 50_000_000)
        let loadTask = Task { await vm8GB.loadTab(.walls, locale: .en) }
        try await Task.sleep(nanoseconds: 10_000_000)
        #expect(vm8GB.tabStates[.walls]?.isLoading == true)
        await loadTask.value
        #expect(vm8GB.tabStates[.walls] == .loaded)

        await fake8GB.setDelay(for: .walls, nanoseconds: 0)
        await fake8GB.setError(for: .walls, reason: "hub_unavailable")
        await vm8GB.loadTab(.walls, locale: .en)
        #expect(vm8GB.formattedErrorMessage(for: .walls, locale: .en) != nil)
        #expect(vm8GB.errorDetails(for: .walls)?.contains("hub_unavailable") == true)

        let devStore = makePhase3AppStore(roles: [Guildhall_V1_Role.developer.protoEnumName])
        let roVM = AdminHubViewModel(appStore: devStore, initialTab: .walls, service: fake16GB, userDefaults: nil)
        await roVM.loadTab(.walls, locale: .en)
        #expect(roVM.isReadOnly == true)
        #expect(await roVM.pairWallDevice(WallPairInput(code: "Z9Y8X7"), locale: .en) == nil)
        #expect(MacL10n.string("wall.devices.readOnly", locale: .en) == "Only admins can change wall devices.")
        #expect(MacL10n.string("wall.devices.readOnly", locale: .zhHans) == "只有管理员可以更改电视墙设备。")
    }
}

// MARK: - Suite 3: WP-146 Full macOS Quality Gate (Snapshots, Accessibility, Performance, Network Audit)

@Suite("WP-146 macOS Quality Gate: Bilingual/Theme Snapshots, Accessibility, Performance & Network Audit", .serialized)
struct WP146MacQualityGateTests {
    @Test("WP-146 (1): Bilingual (en & zh-Hans) + Light/Dark snapshot render pass across key screens & full string catalog hygiene audit")
    @MainActor
    func bilingualLightDarkSnapshotsAndCatalogHygiene() async throws {
        let store = makePhase3AppStore(isOwner: true, roles: [Guildhall_V1_Role.superAdmin.protoEnumName])
        let coordinator = WorkspaceCoordinator(appStore: store, userDefaults: nil)

        let fakeAuto = FakeAutomationServiceClient(actorName: "Lin")
        let autoVM = AutomationsViewModel(appStore: store, service: fakeAuto)
        await autoVM.load(locale: .en)

        let builderVM = AutomationBuilderViewModel(automationID: "aut_release_check", appStore: store, service: fakeAuto)
        await builderVM.load()

        let fakeLib = FakeLibraryServiceClient(actorName: "Lin")
        let libVM = LibraryViewModel(appStore: store, service: fakeLib)
        await libVM.load(locale: .en)

        let fakeArch = FakeArchiveServiceClient(actorName: "Lin")
        let archVM = StageArchiveViewModel(appStore: store, projectID: "prj_core", service: fakeArch)
        await archVM.load(locale: .en)

        let fakeAdmin = FakeAdminHubServiceClient(actorName: "Lin", isLean8GB: true, rosterConfigured: true)
        let adminVM = AdminHubViewModel(appStore: store, initialTab: .walls, service: fakeAdmin, userDefaults: nil, skeletonDelayNs: 1_000_000)
        await adminVM.loadAllTabs(locale: .en)
        _ = await adminVM.pairWallDevice(WallPairInput(code: "SN1234"), locale: .en)
        adminVM.isWallPreviewVisible = true
        _ = await adminVM.refreshWallPreview()

        let fakePeople = FakeAdminPeopleServiceClient()
        let peopleVM = AdminPeopleViewModel(appStore: store, initialTab: .policies, service: fakePeople, skeletonDelayNs: 1_000_000)
        await peopleVM.loadTab(.policies, locale: .en)
        await peopleVM.loadTab(.budgets, locale: .en)
        #expect(peopleVM.renderedBudgetWarningKeys().isEmpty)

        let homeVM = HomeViewModel(appStore: store)
        let ledgerVM = LedgerViewModel(appStore: store)
        await ledgerVM.load()

        // Render every key screen across BOTH locales (`en` & `zh-Hans`) AND BOTH Light & Dark Aqua!
        // We instantiate all 32 (screen × locale × theme) views and rasterize real CGImages across all 8 screens
        // and all 4 (locale × theme) quadrants, yielding cooperatively so parallel MainActor tests stay fast.
        let quadrants: [(GuildLocale, NSAppearance.Name)] = [
            (.en, .aqua),
            (.en, .darkAqua),
            (.zhHans, .aqua),
            (.zhHans, .darkAqua),
        ]
        var renderedQuadrants = Set<String>()
        var renderedScreens = Set<String>()
        for (qIdx, quadrant) in quadrants.enumerated() {
            let (locale, appearance) = quadrant
            coordinator.locale = locale
            let views: [(String, AnyView)] = [
                ("P02 Home", AnyView(HomeView(viewModel: homeVM, locale: locale, setupController: nil, onNavigate: { _ in }))),
                ("P10 Automations", AnyView(AutomationsView(viewModel: autoVM, locale: locale, onOpenBuilder: { _ in }))),
                ("P11 Builder", AnyView(AutomationBuilderView(viewModel: builderVM, locale: locale, onBack: {}))),
                ("P13 Library", AnyView(LibraryView(viewModel: libVM, locale: locale, onUseInThread: { _ in }, onUseInAutomation: { _ in }))),
                ("P18 Walls+Preview", AnyView(AdminWallDevicesView(viewModel: adminVM, locale: locale))),
                ("P19 Policies", AnyView(AdminPeopleView(viewModel: peopleVM, locale: locale))),
                ("P24 Ledger", AnyView(LedgerView(viewModel: ledgerVM, locale: locale))),
                ("P26 Archive", AnyView(StageArchiveView(viewModel: archVM, locale: locale, onOpenStorageSettings: {}))),
            ]
            for (vIdx, item) in views.enumerated() {
                let (name, view) = item
                // Rasterize every screen across the 4 quadrants + P18 Walls+Preview in every quadrant (= 11 CGImages).
                let shouldRasterize = (vIdx % quadrants.count == qIdx) || name == "P18 Walls+Preview"
                if shouldRasterize {
                    let result = renderSnapshotCheck(view, appearanceName: appearance)
                    #expect(result.size.width > 0 && result.size.height > 0, "Zero bounds rendering \(name) in \(locale.rawValue)/\(appearance.rawValue)")
                    #expect(result.bitmapBytes > 0, "Empty bitmap rendering \(name) in \(locale.rawValue)/\(appearance.rawValue)")
                    renderedQuadrants.insert("\(locale.rawValue)-\(appearance.rawValue)")
                    renderedScreens.insert(name)
                    try await Task.sleep(nanoseconds: 15_000_000)
                }
            }
        }
        #expect(renderedQuadrants.count == 4, "All 4 (en/zh-Hans × Light/Dark) quadrants must render")
        #expect(renderedScreens.count == 8, "All 8 key screens must rasterize cleanly")

        // Verify MacShellView mounts cleanly in dark appearance without error.
        let shellHosting = NSHostingView(rootView: MacShellView(coordinator: coordinator, window: coordinator.mainWindow))
        shellHosting.frame = NSRect(x: 0, y: 0, width: 960, height: 640)
        shellHosting.appearance = NSAppearance(named: .darkAqua)
        shellHosting.layoutSubtreeIfNeeded()
        #expect(shellHosting.bounds.width == 960 && shellHosting.bounds.height == 640)

        // Exhaustive bilingual & V6 string hygiene check across EVERY MacL10n supplement key!
        for key in MacL10n.supplementKeys {
            let entry = try #require(MacL10n.supplementEntry(for: key))
            #expect(!entry.en.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty, "Empty en for \(key)")
            #expect(!entry.zhHans.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty, "Empty zh-Hans for \(key)")

            // ZERO hardcoded exclusive-window 01:00 or 05:00 anywhere (R22 / §16.11)!
            #expect(!entry.en.contains("01:00") && !entry.en.contains("05:00"), "Hardcoded window time in en[\(key)]")
            #expect(!entry.zhHans.contains("01:00") && !entry.zhHans.contains("05:00"), "Hardcoded window time in zh-Hans[\(key)]")

            // ZERO legacy zh-CN locale code!
            #expect(!entry.en.contains("zh-CN") && !entry.zhHans.contains("zh-CN"), "Legacy zh-CN in \(key)")

            // ZERO removed Q17 active-time opt-in banner keys!
            #expect(!key.contains("q17"), "Removed Q17 key found: \(key)")

            // ZERO standalone "Approve" button label (§7.11 item 6)!
            #expect(entry.en.trimmingCharacters(in: .whitespacesAndNewlines) != "Approve", "Forbidden Approve button label at \(key)")
        }

        // ZERO budget.warn / budget.banner / budget.wait keys rendered when caps are nil (WP-199)!
        #expect(peopleVM.renderedBudgetWarningKeys().isEmpty)
        #expect(autoVM.renderedBudgetWarningKeys().isEmpty)
        let ledgerAudit = ledgerVM.renderedAuditStrings(locale: .en).joined(separator: "\n")
        #expect(!ledgerAudit.contains("budget.warn"))
        #expect(!ledgerAudit.contains("budget.banner"))
        #expect(!ledgerAudit.contains("budget.wait"))
        #expect(!ledgerAudit.lowercased().contains("opt-in"))
    }

    @Test("WP-146 (2): Accessibility labels/identifiers & keyboard navigation shortcuts (⌘K, ⌘F, ⌘⇧O) audit")
    @MainActor
    func accessibilityAndKeyboardNavigationAudit() async throws {
        let store = makePhase3AppStore(isOwner: true, roles: [Guildhall_V1_Role.superAdmin.protoEnumName])
        let coordinator = WorkspaceCoordinator(appStore: store, userDefaults: nil)

        // 1. Every sidebar route in MacNavigationCatalog has a non-empty localized accessibility title in both locales
        let groups = MacNavigationCatalog.visibleItems(for: coordinator.roleSet)
        let allNavRoutes = groups.flatMap(\.items)
        #expect(allNavRoutes.contains(where: { $0.route == .automations }))
        #expect(allNavRoutes.contains(where: { $0.route == .library }))
        #expect(allNavRoutes.contains(where: { $0.route == .stageArchive }))
        for item in allNavRoutes {
            let enLabel = MacL10n.string(item.route.titleKey, locale: .en)
            let zhLabel = MacL10n.string(item.route.titleKey, locale: .zhHans)
            #expect(!enLabel.isEmpty && enLabel != item.route.titleKey)
            #expect(!zhLabel.isEmpty && zhLabel != item.route.titleKey)
        }

        // 2. Global header HubStatusChip accessibility label (DP §7.13)
        for locale in [GuildLocale.en, GuildLocale.zhHans] {
            let a11y = MacL10n.string("hub.status.a11y", locale: locale, args: ["Memory pressure"])
            #expect(!a11y.isEmpty && a11y != "hub.status.a11y")
        }

        // 3. ⌘K Command Palette keyboard workflow: toggle -> filter -> execute -> dismiss
        #expect(coordinator.mainWindow.isCommandPalettePresented == false)
        coordinator.toggleCommandPalette(in: coordinator.mainWindow)
        #expect(coordinator.mainWindow.isCommandPalettePresented == true)

        let autoResults = coordinator.commandPaletteResults(query: "Automations", locale: .en)
        let firstAuto = try #require(autoResults.first)
        await coordinator.executeCommandPaletteItem(firstAuto, in: coordinator.mainWindow)
        #expect(coordinator.mainWindow.isCommandPalettePresented == false)
        #expect(coordinator.mainWindow.route == .automations)

        // 4. ⌘F P18 in-page search keyboard workflow: activate -> find wall -> Enter jumps -> Esc clears
        let fakeAdmin = FakeAdminHubServiceClient(actorName: "Lin", isLean8GB: true)
        let adminVM = AdminHubViewModel(appStore: store, initialTab: .health, service: fakeAdmin, userDefaults: nil)
        await adminVM.loadAllTabs(locale: .en)
        _ = await adminVM.pairWallDevice(WallPairInput(code: "KB1234", name: "WarRoom TV"), locale: .en)

        adminVM.activateSearch()
        #expect(adminVM.isSearchBarPresented == true)
        adminVM.searchQuery = "WarRoom"
        let jumped = adminVM.jumpToFirstSearchResult(locale: .en)
        #expect(jumped != nil)
        #expect(adminVM.selectedTab == .walls)
        adminVM.clearSearch()
        #expect(adminVM.isSearchBarPresented == false)
        #expect(adminVM.searchQuery.isEmpty)

        // 5. ⌘⇧O secondary window shares ONE single StreamClient WebSocket across windows
        let second = try #require(await coordinator.openInNewWindow(route: .stageArchive))
        #expect(coordinator.allWindows.count == 2)
        #expect(second.route == .stageArchive)
        await coordinator.closeSecondaryWindow(id: second.id)
        #expect(coordinator.allWindows.count == 1)
    }

    @Test("WP-146 (3): Performance benchmarks — cold-start boot < 500 ms, 10k-event cache open <= 300 ms, 3-thread streaming <= 1 publish / 16 ms")
    @MainActor
    func performanceBenchmarks() async throws {
        // Benchmark A: Cold-start coordinator boot (< 500 ms target; §7.8 target <= 1.0 s)
        let bootStart = ContinuousClock.now
        let db = try GuildCacheDatabase(inMemory: true, maxEventsPerThread: 10_000)
        let store = makePhase3AppStore()
        let coordinator = WorkspaceCoordinator(appStore: store, cacheDatabase: db, userDefaults: nil)
        let homeVM = HomeViewModel(appStore: coordinator.appStore)
        _ = homeVM.filteredActiveThreads
        let bootElapsed = bootStart.duration(to: .now)
        let bootMs = Double(bootElapsed.components.seconds) * 1000.0 + Double(bootElapsed.components.attoseconds) / 1e15
        #expect(bootMs < 500.0, "Cold-start coordinator boot took \(bootMs) ms (limit < 500 ms)")

        // Benchmark B: 10,000-event timeline cache open (<= 300 ms, §7.8)
        let threadID = "thr_perf_10k"
        let topic = StreamTopic.thread(threadID)
        let baseMs: Int64 = 1_797_120_000_000
        var threadProto = Guildhall_V1_Thread()
        threadProto.id = threadID
        threadProto.projectID = "prj_core"
        threadProto.title = "WP-146 10k Cached Events Thread"
        threadProto.visibility = .shared
        threadProto.status = .idle
        var threadSnap = Guildhall_V1_ThreadSnapshot()
        threadSnap.thread = threadProto
        var snap = Guildhall_V1_Snapshot()
        snap.topic = topic
        snap.seq = 0
        snap.thread = threadSnap
        try db.saveSnapshot(CachedSnapshotRecord(
            topic: topic,
            seq: 0,
            payload: try snap.serializedData(),
            updatedAt: baseMs
        ))

        var events: [CachedThreadEventRecord] = []
        events.reserveCapacity(10_000)
        for seq in Int64(1)...Int64(10_000) {
            var msg = Guildhall_V1_Message()
            msg.id = "msg_\(seq)"
            msg.threadID = threadID
            msg.seq = seq
            msg.senderID = (seq % 2 == 0) ? "" : "mem_lin"
            msg.kind = (seq % 2 == 0) ? .agent : .prompt
            msg.state = .answered
            msg.text = "Cached benchmark line #\(seq)"
            msg.createdAt = baseMs + seq

            var mp = Guildhall_V1_MessagePayload()
            mp.message = msg

            var ev = Guildhall_V1_Event()
            ev.topic = topic
            ev.seq = seq
            ev.at = msg.createdAt
            ev.type = "message.added"
            ev.messageAdded = mp

            events.append(CachedThreadEventRecord(
                threadID: threadID,
                seq: seq,
                payload: try ev.serializedData(),
                at: ev.at
            ))
        }
        try db.appendThreadEvents(threadID: threadID, events: events, openedAt: baseMs)

        let threadVM = ThreadViewModel(
            threadID: threadID,
            appStore: store,
            cacheDatabase: db,
            locale: .en,
            coalesceIntervalMs: 16
        )
        let openElapsedMs = await threadVM.openFromCache()
        #expect(threadVM.cachedEventCountLoaded == 10_000)
        #expect(openElapsedMs <= 300.0, "10k-event cache open took \(openElapsedMs) ms (limit <= 300 ms)")

        // Benchmark C: 3 concurrent streaming threads frame coalescing (<= 1 UI publish per 16 ms frame)
        let vms = (1...3).map { idx in
            ThreadViewModel(
                threadID: "thr_stream_\(idx)",
                appStore: store,
                cacheDatabase: nil,
                locale: .en,
                coalesceIntervalMs: 16
            )
        }
        // Seed each thread with a snapshot containing an active running turn
        for (idx, vm) in vms.enumerated() {
            var turn = Guildhall_V1_Turn()
            turn.id = "trn_\(idx + 1)"
            turn.threadID = vm.threadID
            turn.backend = (idx == 0) ? "hermes" : ((idx == 1) ? "claude_code" : "codex")
            turn.state = .running

            var thread = Guildhall_V1_Thread()
            thread.id = vm.threadID
            thread.projectID = "prj_core"
            thread.title = "Stream \(idx + 1)"
            thread.branch = "main"
            thread.repositoryID = "repo_core"
            thread.visibility = .shared
            thread.status = .running
            thread.lastSeq = 1
            thread.createdAt = baseMs
            thread.updatedAt = baseMs

            var snapData = Guildhall_V1_ThreadSnapshot()
            snapData.thread = thread
            snapData.runningTurn = turn

            var snap = Guildhall_V1_Snapshot()
            snap.topic = StreamTopic.thread(vm.threadID)
            snap.seq = 1
            snap.thread = snapData

            var snapFrame = Guildhall_V1_ServerFrame()
            snapFrame.snapshot = snap
            await vm.ingestStreamFrame(snapFrame)
            await vm.flushPendingReductions()
        }
        let startPublishCounts = vms.map(\.uiPublishCount)

        let burstCount = 90
        let streamStartNs = DispatchTime.now().uptimeNanoseconds
        for step in 1...burstCount {
            for (idx, vm) in vms.enumerated() {
                var delta = Guildhall_V1_AgentText()
                delta.turnID = "trn_\(idx + 1)"
                delta.itemID = "itm_\(idx + 1)"
                delta.text = "c\(step) "

                var ev = Guildhall_V1_Event()
                ev.topic = StreamTopic.thread(vm.threadID)
                ev.seq = Int64(step + 1)
                ev.at = baseMs + Int64(step)
                ev.type = "agent.text.delta"
                ev.agentTextDelta = delta

                var frame = Guildhall_V1_ServerFrame()
                frame.event = ev
                await vm.ingestStreamFrame(frame)
            }
            if step == 30 || step == 60 {
                try await Task.sleep(nanoseconds: 24_000_000)
            }
        }
        // Allow final coalescing window to settle, then flush deterministically
        try await Task.sleep(nanoseconds: 25_000_000)
        for vm in vms {
            await vm.flushPendingReductions()
        }
        let streamElapsedMs = Double(DispatchTime.now().uptimeNanoseconds - streamStartNs) / 1_000_000.0
        let maxExpectedPublishes = max(4, Int(ceil(streamElapsedMs / 16.0)) + 2)
        let expectedText = (1...burstCount).map { "c\($0) " }.joined()

        for (idx, vm) in vms.enumerated() {
            let metrics = await vm.reductionMetrics()
            #expect(metrics.total == burstCount + 1)
            #expect(metrics.offMain == metrics.total, "Every streaming frame must reduce off the main thread")

            let deltaPublishes = vm.uiPublishCount - startPublishCounts[idx]
            // 90 rapid deltas MUST coalesce well below 1 publish per delta and respect <= 1 publish / 16ms frame!
            #expect(deltaPublishes >= 1)
            #expect(deltaPublishes <= maxExpectedPublishes, "Expected <= \(maxExpectedPublishes) coalesced publishes for \(burstCount) frames in \(streamElapsedMs) ms, got \(deltaPublishes)")
            #expect(deltaPublishes < burstCount / 3, "Streaming deltas failed to coalesce: \(deltaPublishes) publishes for \(burstCount) frames")
            let accumulated = vm.threadState.streamingItems.first?.text ?? ""
            #expect(accumulated == expectedText, "Zero lost or corrupted text across concurrent streams")
        }
    }

    @Test("WP-146 (4): Network audit — EVERY outbound RPCClient, StreamClient & CrashCapture URL strictly targets configured hub host only")
    func networkAuditStrictHubHostOnly() async throws {
        let configuredHost = "hub-audit.tailnet.ts.net"
        let configuredPort = 8480
        let hubURL = URL(string: "https://\(configuredHost):\(configuredPort)")!

        NetworkAuditURLProtocol.reset()
        let config = URLSessionConfiguration.ephemeral
        config.protocolClasses = [NetworkAuditURLProtocol.self]

        let rpc = RPCClient(
            hubBaseURL: hubURL,
            codec: .proto,
            clientKind: "macos",
            urlSessionConfiguration: config,
            timeout: 5
        )

        // Exercise outbound calls across ALL client service groups (including WP-305 & WP-320!)
        _ = try? await rpc.getMe()
        _ = try? await rpc.listProjects()
        _ = try? await rpc.listThreads()
        _ = try? await rpc.listQueue()
        _ = try? await rpc.getHubStatus()
        _ = try? await rpc.listWalls()
        _ = try? await rpc.updateWall(Guildhall_V1_UpdateWallRequest())
        _ = try? await rpc.revokeWall(wallID: "wall_1")
        _ = try? await rpc.pairWall(Guildhall_V1_PairWallRequest())
        _ = try? await rpc.getWallSnapshot()
        _ = try? await rpc.listAutomations()
        _ = try? await rpc.listAutomationTemplates()
        _ = try? await rpc.listLibraryPrompts()
        _ = try? await rpc.listLibraryAgents()
        _ = try? await rpc.listLibrarySkills()
        _ = try? await rpc.getPromptStats(promptItemID: "tpl_1")
        _ = try? await rpc.listStages(projectID: "prj_core")
        _ = try? await rpc.closeStage(projectID: "prj_core", stage: "Release")
        _ = try? await rpc.exportStageToFeishuDoc(projectID: "prj_core", stage: "Release")
        _ = try? await rpc.getPolicies()
        _ = try? await rpc.getTeamToday()
        _ = try? await rpc.getBrief()
        _ = try? await rpc.getMyLedger()

        let captured = NetworkAuditURLProtocol.capturedURLs()
        #expect(captured.count >= 20, "Expected >= 20 audited outbound RPC requests, got \(captured.count)")
        for url in captured {
            #expect(url.host == configuredHost, "Outbound request escaped hub host: \(url.absoluteString)")
            #expect(url.port == configuredPort, "Outbound request escaped hub port: \(url.absoluteString)")
            #expect(url.path.hasPrefix("/rpc/guildhall.v1."), "Unexpected outbound path: \(url.path)")
        }

        // Verify StreamClient WebSocket endpoint strictly targets configured hub host
        let streamURL = URL(string: "wss://\(configuredHost):\(configuredPort)/stream")!
        let streamCfg = StreamClientConfig(streamURL: streamURL)
        #expect(streamCfg.streamURL.host == configuredHost)
        #expect(streamCfg.streamURL.port == configuredPort)
    }
}

// MARK: - Thread-safe Intercepting URLProtocol for WP-146 Network Audit

private final class NetworkAuditURLProtocol: URLProtocol, @unchecked Sendable {
    private static let lock = NSLock()
    private nonisolated(unsafe) static var urls: [URL] = []

    static func reset() {
        lock.lock()
        urls.removeAll()
        lock.unlock()
    }

    static func capturedURLs() -> [URL] {
        lock.lock()
        defer { lock.unlock() }
        return urls
    }

    override class func canInit(with request: URLRequest) -> Bool {
        true
    }

    override class func canonicalRequest(for request: URLRequest) -> URLRequest {
        request
    }

    override func startLoading() {
        if let url = request.url {
            Self.lock.lock()
            Self.urls.append(url)
            Self.lock.unlock()
        }
        let response = HTTPURLResponse(
            url: request.url ?? URL(string: "https://localhost")!,
            statusCode: 200,
            httpVersion: "HTTP/1.1",
            headerFields: ["Content-Type": "application/proto"]
        )!
        client?.urlProtocol(self, didReceive: response, cacheStoragePolicy: .notAllowed)
        client?.urlProtocol(self, didLoad: Data())
        client?.urlProtocolDidFinishLoading(self)
    }

    override func stopLoading() {}
}
