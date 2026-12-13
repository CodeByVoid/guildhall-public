// GuildHallMacTests — Comprehensive Acceptance Tests for:
// - WP-188 Exclusive window editor & dynamic placeholder strings (ZERO hardcoded 01:00 / 05:00)
// - WP-189 Storage, Git archive remote (6 checks + SSH host key), off-site backup targets, restore drills & retention
// - WP-190 4-step Build node wizard (Choose -> Install w/ 30m token expiry/renewal -> Wait -> Smoke job)
// - WP-191 Cloud runners admin controls (write-only token, "No cap", "Run test job", busy delete guard)
// - WP-197 P28 First-run setup V6 steps 1–13 (en & zh-Hans, solo pre-fill, Chairman/CTO executive grants,
//          step 8 & step 9 test gates, skipped steps 7/10/11/13 + P18 UPS warning, notice v1 publish, GRDB quit-and-resume)
// - WP-220 macOS Phase 2 pages: P14 Analytics, P15 Team dashboard, P23 Morning brief, P24 Usage ledger
//          (permanent WhatIsRecordedCardView, active-time on/off switch, Unlimited budgets, ZERO Q17 banner),
//          and upgraded P25 Daily updates (08:05 draft, inline edit, ConfirmDailyUpdate).

import Foundation
import GuildHallMacCore
import GuildKitCore
import GuildKitData
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Testing

@MainActor
private func makeV6AppStore(
    memberID: String = "mem_lin",
    memberName: String = "Lin",
    isOwner: Bool = false,
    roles: Set<String> = [Guildhall_V1_Role.admin.protoEnumName],
    activeTimeEnabled: Bool = true,
    nowMs: Int64 = 1_797_120_000_000
) -> AppStore {
    let manualClock = ManualGuildClock(initialMs: nowMs)
    let clock = ServerOffsetClock(base: manualClock)
    let store = AppStore(hubURLString: "http://127.0.0.1:8480", clock: clock)
    let stream = StreamClient(
        config: StreamClientConfig(streamURL: URL(string: "ws://127.0.0.1:8480/stream")!, pingIntervalSeconds: 0),
        tokenProvider: { ("tok_v6", "dev_v6") }
    )
    store.attachSharedSessionForTesting(
        member: MemberRecord(id: memberID, name: memberName, isOwner: isOwner),
        isOwner: isOwner,
        roles: roles,
        privacy: PrivacyRecord(currentVersion: 1, ackedVersion: 1),
        streamClient: stream
    )
    store.activeTimeEnabled = activeTimeEnabled
    store.promptRetentionDays = 180
    store.crashReportsMemberEnabled = true
    store.crashReportsAdminEnabled = true
    store.diagnosticsRetentionDays = 90
    store.hubStatusStore.updateConnectionState(.connected(bootID: "boot_v6", serverTimeMs: nowMs))
    store.projectStore.replaceProjects([
        ProjectRecord(id: "prj_core", name: "Guild Hall Core", stage: "Phase 2", defaultBackend: "claude_code"),
        ProjectRecord(id: "prj_mobile", name: "Mobile Apps", stage: "Phase 2", defaultBackend: "codex"),
    ])
    return store
}

// MARK: - Suite 1: WP-188 Exclusive Window Editor

@Suite("WP-188 Exclusive Window Editor & Zero Hardcoded Times Acceptance Tests")
struct WP188ExclusiveWindowTests {
    @Test("WP-188: 00:00–09:00 fails length validation; 22:00–02:00 saves with derived 23:30/00:30/02:30; Sunday 03:10 overlap warns; heavy node shows Not needed now; ZERO literal 01:00/05:00")
    @MainActor
    func exclusiveWindowValidationSaveDerivedAndZeroHardcodedTimes() async throws {
        let store = makeV6AppStore(roles: [Guildhall_V1_Role.admin.protoEnumName])
        let fake = FakeAdminHubServiceClient(actorName: "Lin", isLean8GB: true, rosterConfigured: true)
        await fake.setAllNodesOffline()

        let vm = AdminHubViewModel(appStore: store, initialTab: .queue, service: fake, userDefaults: nil, skeletonDelayNs: 1_000_000)
        await vm.loadAllTabs(locale: .en)

        // 1. 00:00–09:00 (9 hours > 8h max) MUST fail with window.err.length!
        vm.exclusiveWindowDraft.start = "00:00"
        vm.exclusiveWindowDraft.end = "09:00"
        vm.exclusiveWindowDraft.days = ExclusiveWindowLogic.canonicalDays
        #expect(vm.exclusiveWindowValidation.isValid == false)
        #expect(vm.exclusiveWindowValidation.errorKey == "window.err.length")
        #expect(await vm.saveExclusiveWindow(locale: .en) == nil)
        #expect(MacL10n.string("window.err.length", locale: .en) == "The window must be between 1 and 8 hours.")
        #expect(MacL10n.string("window.err.length", locale: .zhHans) == "窗口时长必须在 1 到 8 小时之间。")

        // 2. Same start and end MUST fail with window.err.same!
        vm.exclusiveWindowDraft.start = "02:00"
        vm.exclusiveWindowDraft.end = "02:00"
        #expect(vm.exclusiveWindowValidation.isValid == false)
        #expect(vm.exclusiveWindowValidation.errorKey == "window.err.same")

        // 3. Window overlapping Sunday 03:10 emits non-blocking window.warn.backup warning (still valid!).
        vm.exclusiveWindowDraft.start = "01:30"
        vm.exclusiveWindowDraft.end = "04:00"
        vm.exclusiveWindowDraft.days = ["sun"]
        #expect(vm.exclusiveWindowValidation.isValid == true)
        #expect(vm.exclusiveWindowValidation.overlapsWeeklyBackup == true)
        #expect(MacL10n.string("window.warn.backup", locale: .en).contains("Sunday 03:10"))
        #expect(MacL10n.string("window.warn.backup", locale: .zhHans).contains("03:10"))

        // 4. 22:00–02:00 across all 7 days saves, emits window.changed, audits old & new, and derives 23:30 / 00:30 / 02:30!
        vm.exclusiveWindowDraft.enabled = true
        vm.exclusiveWindowDraft.start = "22:00"
        vm.exclusiveWindowDraft.end = "02:00"
        vm.exclusiveWindowDraft.days = ExclusiveWindowLogic.canonicalDays
        #expect(vm.exclusiveWindowValidation.isValid == true)
        #expect(vm.exclusiveWindowValidation.crossesMidnight == true)
        #expect(vm.exclusiveWindowValidation.derivedCleanup1 == "23:30")
        #expect(vm.exclusiveWindowValidation.derivedCleanup2 == "00:30")
        #expect(vm.exclusiveWindowValidation.derivedRestoreDrill == "02:30")

        let saved = try #require(await vm.saveExclusiveWindow(locale: .en))
        #expect(saved.derivedTimes["cleanup_nightly"] == "23:30")
        #expect(saved.derivedTimes["cleanup_sunday"] == "00:30")
        #expect(saved.derivedTimes["restore_drill"] == "02:30")
        #expect(await fake.windowChangedEventCount == 1)
        let auditPair = try #require(await fake.lastWindowChangedAudit)
        #expect(auditPair.oldValue.contains("23:00"))
        #expect(auditPair.newValue.contains("22:00"))
        #expect(auditPair.newValue.contains("02:00"))

        // 5. ZERO literal "01:00" or "05:00" across ALL rendered WP-188 strings in both en and zh-Hans!
        for locale in [GuildLocale.en, GuildLocale.zhHans] {
            let rendered = vm.exclusiveWindowRenderedStrings(locale: locale).joined(separator: "\n")
            #expect(rendered.contains("22:00"))
            #expect(rendered.contains("02:00"))
            #expect(rendered.contains("23:30"))
            #expect(rendered.contains("00:30"))
            #expect(rendered.contains("02:30"))
            #expect(!rendered.contains("01:00"), "Hardcoded 01:00 leaked in \(locale.rawValue)")
            #expect(!rendered.contains("05:00"), "Hardcoded 05:00 leaked in \(locale.rawValue)")
        }

        // 6. Heavy-capable build node online shows "Not needed now: heavy jobs run on Mac-Studio-Builder."!
        await fake.bringNodeOnline(nodeID: "nod_mac_studio", capabilities: ["xcode:16.4", "heavy:true"])
        await vm.loadTab(.queue, locale: .en)
        let targetEn = try #require(vm.exclusiveWindowNotNeededTarget(locale: .en))
        #expect(targetEn == "Mac-Studio-Builder")
        #expect(ExclusiveWindowLogic.notNeededText(whereLabel: targetEn, locale: .en) == "Not needed now: heavy jobs run on Mac-Studio-Builder.")
        #expect(ExclusiveWindowLogic.notNeededText(whereLabel: targetEn, locale: .zhHans) == "当前不需要：重任务在Mac-Studio-Builder上运行。")

        // 7. Non-admin sees editor read-only and save is blocked!
        let devStore = makeV6AppStore(roles: [Guildhall_V1_Role.developer.protoEnumName])
        let devVM = AdminHubViewModel(appStore: devStore, initialTab: .queue, service: fake, userDefaults: nil)
        await devVM.loadAllTabs(locale: .en)
        #expect(devVM.isReadOnly == true)
        #expect(await devVM.saveExclusiveWindow(locale: .en) == nil)
    }
}

// MARK: - Suite 2: WP-189 Storage, Archive Remote, Backup Targets & Restore Drills

@Suite("WP-189 Storage, Git Archive Remote, Off-site Backup Targets & Restore Drills Acceptance Tests")
struct WP189StorageArchiveBackupTests {
    @Test("WP-189: 6-check archive connectivity pass/fail, SSH host-key confirm, write-only token redaction, backup & restore drills, and retention summary in en & zh-Hans")
    @MainActor
    func archiveSixChecksBackupAndRestoreDrills() async throws {
        let store = makeV6AppStore(roles: [Guildhall_V1_Role.admin.protoEnumName])
        let fake = FakeAdminHubServiceClient(actorName: "Lin", isLean8GB: true)
        let vm = AdminHubViewModel(appStore: store, initialTab: .storage, service: fake, userDefaults: nil)
        await vm.loadTab(.storage, locale: .en)

        // Empty states & retention strings in en & zh-Hans
        #expect(vm.archiveRemoteDetail == nil)
        #expect(vm.backupTargetDetails.isEmpty)
        #expect(vm.isDiskSmall == true)
        #expect(vm.retentionSummary.hourlyCount == 12)
        #expect(vm.retentionSummary.dailyCount == 3)
        #expect(vm.retentionSummary.weeklyCount == 2)
        #expect(MacL10n.string("storage.retention.archive", locale: .en) == "Stage archives: kept forever, here and on the archive remote.")
        #expect(MacL10n.string("storage.retention.archive", locale: .zhHans) == "阶段归档：永久保留，本地和归档远程仓库各一份。")
        #expect(MacL10n.string("storage.capacity.archive", locale: .en) == "Expected archive growth: about 2–6 GB per year for a team under 10.")
        #expect(MacL10n.string("storage.capacity.archive", locale: .zhHans) == "预计归档增长：10 人以下团队每年约 2–6 GB。")

        // Save SSH deploy key archive remote -> copyable pubkey generated
        let savedRemote = try #require(await vm.saveArchiveRemote(AdminArchiveRemoteSaveInput(
            url: "git@git.example.com:guildhall/archive.git",
            authKind: .sshDeployKey,
            generateSSHKey: true,
            layout: .singleRepo,
            branchTemplate: "archive/{project}"
        )))
        #expect(savedRemote.sshPublicKey.hasPrefix("ssh-ed25519 "))
        #expect(savedRemote.secretSet == true)

        // Fail at DNS -> stops at step 1 with error text
        await fake.setSimulatedArchiveFailure(atCheck: "dns")
        let dnsFail = try #require(await vm.testArchiveRemote(useSaved: true))
        #expect(dnsFail.passed == false)
        #expect(dnsFail.checks.map(\.key) == ["dns"])
        #expect(dnsFail.checks[0].failed == true)
        #expect(!dnsFail.checks[0].errorText.isEmpty)

        // Fail at write -> stops at check 6 after 5 passes
        await fake.setSimulatedArchiveFailure(atCheck: "write")
        let writeFail = try #require(await vm.testArchiveRemote(useSaved: true))
        #expect(writeFail.passed == false)
        #expect(writeFail.checks.count == 6)
        let firstFivePassed = writeFail.checks.prefix(5).allSatisfy { $0.passed }
        #expect(firstFivePassed)
        #expect(writeFail.checks.last?.key == "write")
        #expect(writeFail.checks.last?.failed == true)

        // Pass all 6 checks + SSH host-key fingerprint confirm
        await fake.setSimulatedArchiveFailure(atCheck: nil)
        let allPass = try #require(await vm.testArchiveRemote(useSaved: true))
        #expect(allPass.passed == true)
        #expect(allPass.checks.count == 6)
        let allSixPassed = allPass.checks.allSatisfy { $0.passed }
        #expect(allSixPassed)
        for check in allPass.checks {
            let labelEn = MacL10n.string(check.archiveCheckLocalizationKey, locale: .en)
            let labelZh = MacL10n.string(check.archiveCheckLocalizationKey, locale: .zhHans)
            #expect(!labelEn.isEmpty && labelEn != check.archiveCheckLocalizationKey)
            #expect(!labelZh.isEmpty && labelZh != check.archiveCheckLocalizationKey)
        }
        let fp = try #require(allPass.hostKeyFingerprint)
        let confirmed = try #require(await vm.confirmArchiveHostKeyFingerprint(fp))
        #expect(confirmed.hostKeyFingerprint == fp)

        // Save HTTPS token archive remote -> write-only token never leaks in audit logs
        let secretToken = "ghp_writeOnlySuperSecretToken987654"
        _ = try #require(await vm.saveArchiveRemote(AdminArchiveRemoteSaveInput(
            url: "https://git.example.com/guildhall/{project}.git",
            authKind: .httpsToken,
            token: secretToken,
            layout: .repoPerProject,
            urlTemplate: "https://git.example.com/guildhall/{project}.git",
            expectedVersion: confirmed.version
        )))
        let allAuditText = await fake.auditEntries.map { "\($0.action) \($0.target) \($0.detail)" }.joined(separator: "\n")
        #expect(!allAuditText.contains(secretToken))

        // Backup targets: add S3 + external disk, test connection, Test backup now, Test restore of latest set, Delete w/ confirm
        let s3Target = try #require(await vm.saveBackupTarget(AdminBackupTargetSaveInput(
            name: "MinIO-Offsite",
            kind: .s3,
            s3Endpoint: "https://s3.internal.example",
            s3Bucket: "guildhall-backups",
            s3AccessKeyID: "AKIAFAKE",
            secret: "s3_secret_never_logged"
        )))
        #expect(s3Target.secretSet == true)
        #expect(vm.backupTargetDetails.count == 1)

        let connRes = try #require(await vm.testBackupTargetConnection(id: s3Target.id))
        #expect(connRes.passed == true)

        let backupRes = try #require(await vm.runBackupTestNow(targetID: s3Target.id))
        #expect(backupRes.passed == true)

        let drill = try #require(await vm.runRestoreDrill(targetID: s3Target.id))
        #expect(drill.passed == true)
        #expect(drill.integrityCheckOK == true)
        #expect(drill.checksumOK == true)
        #expect(drill.scratchDeleted == true)
        #expect(vm.restoreDrills.count == 1)

        // Delete requires exact name confirmation
        await vm.deleteBackupTarget(id: s3Target.id, confirmName: "Wrong-Name")
        #expect(vm.backupTargetDetails.count == 1)
        await vm.deleteBackupTarget(id: s3Target.id, confirmName: "MinIO-Offsite")
        #expect(vm.backupTargetDetails.isEmpty)

        // Ensure S3 secret never appeared in audit log
        let postBackupAudits = await fake.auditEntries.map { "\($0.detail)" }.joined(separator: "\n")
        #expect(!postBackupAudits.contains("s3_secret_never_logged"))
    }
}

// MARK: - Suite 3: WP-190 4-Step Build Node Wizard & WP-191 Cloud Runners

@Suite("WP-190 4-Step Build Node Wizard & WP-191 Cloud Runners Acceptance Tests")
struct WP190AndWP191Tests {
    @Test("WP-190: 4-step Windows wizard reaches step 4 smoke job, handles 30m token expiry + renewal, and enforces clock skew <= 2s")
    @MainActor
    func fourStepBuildNodeWizardAndTokenRenewal() async throws {
        final class TestClock: @unchecked Sendable {
            var nowMs: Int64
            init(_ v: Int64) { self.nowMs = v }
        }
        let testClock = TestClock(1_797_120_000_000)
        let fake = FakeAdminHubServiceClient(actorName: "Lin", isLean8GB: true)
        await fake.setSimulatedClockNowMs(testClock.nowMs)

        let wizard = BuildNodeWizardViewModel(
            service: fake,
            isSuperAdmin: false,
            clockProvider: { testClock.nowMs }
        )

        // Step 1: Choose (Windows, trusted signing off by default!)
        #expect(wizard.currentStep == .choose)
        #expect(wizard.trustedSigning == false)
        wizard.os = .windows
        wizard.name = "Win11-Studio"
        wizard.labelsText = "windows, heavy"
        wizard.overflow = true

        // Step 2: Install -> exact Windows PowerShell command + 30 min expiry
        let firstEnrol = try #require(await wizard.generateInstallToken())
        #expect(wizard.currentStep == .install)
        #expect(firstEnrol.installCommand.contains(#"ops\node\install-windows.ps1"#))
        #expect(firstEnrol.runbookLink.contains("windows.md"))
        #expect(wizard.isTokenExpired(nowMs: testClock.nowMs) == false)
        #expect(wizard.remainingTokenSeconds(nowMs: testClock.nowMs) == 1_800)

        // Advance clock past 30 minutes -> expired -> Make a new token works!
        testClock.nowMs += 31 * 60 * 1_000
        await fake.setSimulatedClockNowMs(testClock.nowMs)
        #expect(wizard.isTokenExpired(nowMs: testClock.nowMs) == true)

        let renewed = try #require(await wizard.makeNewToken())
        #expect(renewed.oneTimeToken != firstEnrol.oneTimeToken)
        #expect(wizard.isTokenExpired(nowMs: testClock.nowMs) == false)
        #expect(wizard.tokenGenerationCount == 2)

        // Step 3: Wait -> clock skew > 2s fails check, then healthy node passes all 4 checks!
        await fake.bringNodeOnline(nodeID: renewed.node.id, capabilities: ["windows:11", "msvc:17", "heavy:true"])
        await fake.setSimulatedNodeHealth(clockSkewMs: 3_500, diskFreePercent: 62, toolchainDiff: [])
        await wizard.advanceToWaitAndRefresh()
        #expect(wizard.currentStep == .wait)
        #expect(wizard.allWaitChecksPassed == false)
        #expect(wizard.waitChecks.first(where: { $0.key == "clock" })?.failed == true)

        await fake.setSimulatedNodeHealth(clockSkewMs: 80, diskFreePercent: 68, toolchainDiff: [])
        _ = await wizard.pollNodeChecks()
        #expect(wizard.allWaitChecksPassed == true)

        // Step 4: Smoke job -> passes with live log!
        let smoke = try #require(await wizard.runSmokeJob())
        #expect(wizard.currentStep == .smokeJob)
        #expect(smoke.passed == true)
        #expect(smoke.exitCode == 0)
        #expect(!smoke.logLines.isEmpty)
        #expect(wizard.isCompleted == true)

        // Verify Linux (Android-only) & macOS platform install commands
        #expect(BuildNodeWizardViewModel.platformInstallCommand(os: .linux, hubURL: "https://hub", token: "t", certPin: "p").contains("ops/node/install-linux.sh"))
        #expect(BuildNodeWizardViewModel.platformInstallCommand(os: .macos, hubURL: "https://hub", token: "t", certPin: "p").contains("ops/node/install-mac.sh"))
    }

    @Test("WP-191: Cloud runner 'No cap' default, write-only token, 'Run test job' timing line, enable/disable & busy delete refusal")
    @MainActor
    func cloudRunnersLifecycleAndNoCap() async throws {
        let store = makeV6AppStore(roles: [Guildhall_V1_Role.admin.protoEnumName])
        let fake = FakeAdminHubServiceClient(actorName: "Lin", isLean8GB: true)
        await fake.setSimulatedCloudRunnerTest(delaySeconds: 14, fail: false)
        let vm = AdminHubViewModel(appStore: store, initialTab: .queue, service: fake, userDefaults: nil)
        await vm.loadAllTabs(locale: .en)

        // Empty state in en & zh-Hans
        #expect(vm.cloudRunners.isEmpty)
        #expect(MacL10n.string("mac.admin.cloud.emptyV6", locale: .en).contains("No cloud runner."))
        #expect(MacL10n.string("mac.admin.cloud.emptyV6", locale: .zhHans).contains("没有云端构建器。"))
        #expect(MacL10n.string("mac.admin.cloud.noCap", locale: .en) == "No cap")
        #expect(MacL10n.string("mac.admin.cloud.noCap", locale: .zhHans) == "不设上限")

        // Add runner with nil spend cap ("No cap") & write-only token
        let secret = "ghp_cloudRunnerWriteOnlySecret123"
        let created = try #require(await vm.saveCloudRunner(AdminCloudRunnerSaveInput(
            name: "GitHub-Win",
            provider: .githubActions,
            repository: "acme/guildhall-ci",
            labels: ["windows", "heavy"],
            token: secret,
            costPerMinuteNote: "$0.016/min",
            spendCapMicro: nil
        )))
        #expect(created.spendCapMicro == nil)
        #expect(created.secretSet == true)
        #expect(created.enabled == false)

        // Enabling before running test job is refused
        #expect(await vm.setCloudRunnerEnabled(id: created.id, enabled: true) == nil)
        #expect(vm.actionError != nil)

        // Run test job -> "Started after 14 s · passed" / "14 秒后开始 · passed"
        let testRes = try #require(await vm.testCloudRunner(id: created.id))
        #expect(testRes.passed == true)
        #expect(testRes.formattedLine(locale: .en) == "Started after 14 s · passed")
        #expect(testRes.formattedLine(locale: .zhHans) == "14 秒后开始 · passed")

        // Enable succeeds after passing test
        let enabled = try #require(await vm.setCloudRunnerEnabled(id: created.id, enabled: true))
        #expect(enabled.enabled == true)

        // Delete refused while a job is running on it
        await fake.setRunningCloudRunnerJob(runnerID: created.id, running: true)
        #expect(await vm.deleteCloudRunner(id: created.id, confirmName: "GitHub-Win") == false)
        #expect(vm.cloudRunners.count == 1)

        // Delete succeeds once job finishes and name matches
        await fake.setRunningCloudRunnerJob(runnerID: created.id, running: false)
        #expect(await vm.deleteCloudRunner(id: created.id, confirmName: "GitHub-Win") == true)
        #expect(vm.cloudRunners.isEmpty)

        // Token never leaked into audit entries
        let audits = await fake.auditEntries.map(\.detail).joined(separator: "\n")
        #expect(!audits.contains(secret))
    }
}

// MARK: - Suite 4: WP-197 P28 First-Run Setup V6 Steps 1–13

@Suite("WP-197 P28 First-Run Setup V6 Steps 1–13 Acceptance Tests")
struct WP197SetupV6Tests {
    @Test("WP-197: Completes all 13 steps in en & zh-Hans (skipping 7, 10, 11, 13 once), blocks steps 8 & 9 while tests fail, publishes notice v1, records Chairman/CTO executive grants & solo pre-fill")
    @MainActor
    func fullThirteenStepCompletionAndGatesBothLocales() async throws {
        for locale in [GuildLocale.en, GuildLocale.zhHans] {
            let fake = FakeSetupServiceClient(
                memoryBytes: 8 * 1_073_741_824,
                detectedProfile: .lean,
                diskClass: "small",
                directoryMembers: [
                    SetupMemberOption(id: "mem_owner", name: "Lin", feishuAccount: "lin@acme.test"),
                    SetupMemberOption(id: "mem_wei", name: "Wei", feishuAccount: "wei@acme.test"),
                ],
                upsDetected: false
            )
            let controller = SetupWizardController(
                hubKey: "https://hub-wp197-\(locale.rawValue).ts.net",
                service: fake,
                persistence: InMemorySetupPersistenceStore()
            )
            #expect(controller.registry.implementedSteps.count == 13)
            await controller.loadAndResume()

            // Steps 1–5
            controller.orgDraft.organizationName = "Acme Guild"
            controller.newProjectName = "Core"
            controller.addDraftProject()
            #expect(await controller.completeStep1Organization(locale: locale) == true)
            #expect(await controller.completeStep2HubProfile(locale: locale) == true)

            controller.newProviderLabel = "Primary Claude"
            controller.newProviderAPIKey = "sk-ant-ephemeral"
            let acc = try #require(await controller.saveNewProviderAccount(locale: locale))
            await controller.setVendorTermsChecked(accountID: acc.id, checked: true)
            _ = await controller.runProviderConnectionTest(accountID: acc.id)
            #expect(await controller.completeStep3Providers(locale: locale) == true)

            _ = await controller.runToolchainCheckTest()
            #expect(await controller.completeStep4Toolchains(locale: locale) == true)
            #expect(await controller.completeStep5CleanupPolicy(locale: locale) == true)
            // Advances directly to step 6!
            #expect(controller.selectedStepID == .rolesOnDuty)

            // Step 6: Roles & on-duty with Chairman & CTO executive Feishu accounts!
            #expect(MacL10n.string("mac.setup.s6.chairmanLabel", locale: locale) == (locale == .zhHans ? "董事长" : "Chairman"))
            #expect(MacL10n.string("mac.setup.s6.ctoLabel", locale: locale) == (locale == .zhHans ? "首席技术官" : "CTO"))
            controller.rolesDraft.ownerMemberID = "mem_owner"
            controller.rolesDraft.ownerConfirmed = true
            controller.rolesDraft.superAdminIDs = ["mem_owner"]
            controller.rolesDraft.adminIDs = ["mem_wei"]
            controller.rolesDraft.chairmanFeishuAccount = "chairman@acme.test"
            controller.rolesDraft.ctoFeishuAccount = "cto@acme.test"
            controller.rolesDraft.onDutyPrimaryID = "mem_owner"
            controller.rolesDraft.onDutyBackupID = "mem_wei"
            #expect(await controller.completeStep6RolesAndOnDuty(locale: locale) == true)
            #expect(controller.status(for: .rolesOnDuty) == .done)
            let grants = await fake.grantedRoles
            #expect(grants.contains(where: { $0.subject == "chairman@acme.test" && $0.role == .executive }))
            #expect(grants.contains(where: { $0.subject == "cto@acme.test" && $0.role == .executive }))

            // Step 7: Build node skipped once
            #expect(controller.selectedStepID == .buildNode)
            #expect(await controller.skipStep(.buildNode) == true)
            #expect(controller.status(for: .buildNode) == .skipped)

            // Step 8: Git archive remote — CANNOT complete while Test connection fails!
            #expect(controller.selectedStepID == .archiveRemote)
            controller.archiveDraft.url = "git@git.acme.test:guildhall/archive.git"
            await fake.setV6Failures(archiveFail: true, backupFail: false)
            let failedArchive = try #require(await controller.saveAndTestStep8ArchiveRemote(locale: locale))
            #expect(failedArchive.passed == false)
            #expect(await controller.completeStep8ArchiveRemote(locale: locale) == false)
            #expect(controller.status(for: .archiveRemote) == .failed)

            await fake.setV6Failures(archiveFail: false, backupFail: false)
            let passedArchive = try #require(await controller.saveAndTestStep8ArchiveRemote(locale: locale))
            #expect(passedArchive.passed == true)
            #expect(await controller.completeStep8ArchiveRemote(locale: locale) == true)
            #expect(controller.status(for: .archiveRemote) == .done)

            // Step 9: Backup target — CANNOT complete while Test backup fails!
            #expect(controller.selectedStepID == .backupTarget)
            controller.backupDraft.name = "USB-Backup"
            controller.backupDraft.kind = "external_disk"
            controller.backupDraft.mountPath = "/Volumes/Backup"
            await fake.setV6Failures(archiveFail: false, backupFail: true)
            let failedBackup = try #require(await controller.saveAndRunStep9BackupTest(locale: locale))
            #expect(failedBackup.passed == false)
            #expect(await controller.completeStep9BackupTarget(locale: locale) == false)
            #expect(controller.status(for: .backupTarget) == .failed)

            await fake.setV6Failures(archiveFail: false, backupFail: false)
            let passedBackup = try #require(await controller.saveAndRunStep9BackupTest(locale: locale))
            #expect(passedBackup.passed == true)
            #expect(await controller.completeStep9BackupTarget(locale: locale) == true)
            #expect(controller.status(for: .backupTarget) == .done)

            // Step 10: Developer accounts (verify confirmed gate, then skip once)
            #expect(controller.selectedStepID == .developerAccounts)
            #expect(controller.devAccountsDraft.isAllShippedPlatformsConfirmed == false)
            #expect(await controller.completeStep10DeveloperAccounts(locale: locale) == false)
            #expect(await controller.skipStep(.developerAccounts) == true)
            #expect(controller.status(for: .developerAccounts) == .skipped)

            // Step 11: UPS detection (verify exact bilingual no-UPS text, skip leaves P18 warning!)
            #expect(controller.selectedStepID == .ups)
            let upsRes = try #require(await controller.checkStep11UPS())
            #expect(upsRes.detected == false)
            #expect(MacL10n.string("mac.setup.s11.notDetected", locale: locale) == (
                locale == .zhHans
                    ? "未检测到 UPS。请用 USB 连接 UPS，然后点击“再次检查”。"
                    : "No UPS detected. Connect the UPS by USB, then press Check again."
            ))
            #expect(await controller.skipStep(.ups) == true)
            #expect(controller.status(for: .ups) == .skipped)
            #expect(await fake.p18Warnings.contains("ups_not_detected_skipped"))

            // Step 12: Privacy notice & diagnostics defaults -> publishes v1 (audited)!
            #expect(controller.selectedStepID == .privacyDiagnostics)
            #expect(MacL10n.string("mac.setup.s12.defaultActiveTime", locale: locale) == (locale == .zhHans ? "活跃时间：开启" : "Active time: on"))
            #expect(MacL10n.string("mac.setup.s12.defaultCrashReports", locale: locale) == (locale == .zhHans ? "崩溃报告：开启" : "Crash reports: on"))
            #expect(MacL10n.string("mac.setup.s12.defaultPromptRetention", locale: locale) == (locale == .zhHans ? "提示词保留：180 天" : "Prompt retention: 180 days"))
            #expect(MacL10n.string("mac.setup.s12.defaultCrashRetention", locale: locale) == (locale == .zhHans ? "崩溃报告保留：90 天" : "Crash report retention: 90 days"))
            #expect(await controller.completeStep12PrivacyAndDiagnostics(locale: locale) == true)
            #expect(controller.privacyDraft.publishedVersion == 1)
            #expect(await fake.publishedPrivacyNotice?.version == 1)

            // Step 13: Budgets (defaults to Unlimited, skip once -> lands on Summary!)
            #expect(controller.selectedStepID == .budgets)
            #expect(controller.budgetsDraft.allUnlimited == true)
            #expect(await controller.skipStep(.budgets) == true)
            #expect(controller.status(for: .budgets) == .skipped)
            #expect(controller.showingSummary == true)
            #expect(controller.allStepsComplete == true)

            // Final Summary includes open warnings (UPS skipped + lean no build node + unconfirmed dev accounts)
            #expect(controller.openSummaryWarnings.contains(where: { $0.stepID == .ups }))

            // Audit log lists exactly 13 `setup.step_completed` completions!
            let completedKeys = await fake.auditLog
                .filter { $0.action == "setup.step_completed" }
                .map(\.target)
            #expect(completedKeys.count == 13)
        }
    }

    @Test("WP-197: Step 6 solo mode with 1 account pre-fills every role & explains solo mode; GRDB persists steps 6–13 across quit/resume")
    @MainActor
    func step6SoloPrefillAndGRDBQuitResumeAcrossV6Steps() async throws {
        let tempDBURL = FileManager.default.temporaryDirectory
            .appendingPathComponent("wp197-resume-\(UUID().uuidString).sqlite")
        defer { try? FileManager.default.removeItem(at: tempDBURL) }

        let soloFake = FakeSetupServiceClient(
            directoryMembers: [
                SetupMemberOption(id: "mem_solo", name: "Founder", feishuAccount: "founder@solo.test"),
            ]
        )

        do {
            let db1 = try GuildCacheDatabase(path: tempDBURL.path)
            let w1 = SetupWizardController(
                hubKey: "https://solo.ts.net",
                service: soloFake,
                persistence: GRDBSetupPersistenceStore(database: db1)
            )
            await w1.loadAndResume()

            // Solo mode automatically detected & pre-filled!
            #expect(w1.rolesDraft.isSoloMode == true)
            #expect(w1.rolesDraft.ownerMemberID == "mem_solo")
            #expect(w1.rolesDraft.ownerConfirmed == true)
            #expect(w1.rolesDraft.superAdminIDs == ["mem_solo"])
            #expect(w1.rolesDraft.adminIDs == ["mem_solo"])
            #expect(w1.rolesDraft.onDutyPrimaryID == "mem_solo")
            #expect(!MacL10n.string("mac.setup.s6.soloExplain", locale: .en).isEmpty)
            #expect(!MacL10n.string("mac.setup.s6.soloExplain", locale: .zhHans).isEmpty)

            // Complete through step 8, save draft for step 9 with write-only secret, then quit.
            w1.orgDraft.organizationName = "Solo Studio"
            w1.newProjectName = "SoloApp"
            w1.addDraftProject()
            _ = await w1.completeStep1Organization(locale: .en)
            _ = await w1.completeStep2HubProfile(locale: .en)
            w1.newProviderLabel = "Anthropic"
            w1.newProviderAPIKey = "sk-solo"
            let acc = try #require(await w1.saveNewProviderAccount(locale: .en))
            await w1.setVendorTermsChecked(accountID: acc.id, checked: true)
            _ = await w1.runProviderConnectionTest(accountID: acc.id)
            _ = await w1.completeStep3Providers(locale: .en)
            _ = await w1.runToolchainCheckTest()
            _ = await w1.completeStep4Toolchains(locale: .en)
            _ = await w1.completeStep5CleanupPolicy(locale: .en)
            _ = await w1.completeStep6RolesAndOnDuty(locale: .en)
            _ = await w1.skipStep(.buildNode)
            w1.archiveDraft.url = "git@git.solo.test:solo/archive.git"
            _ = await w1.saveAndTestStep8ArchiveRemote(locale: .en)
            _ = await w1.completeStep8ArchiveRemote(locale: .en)
            #expect(w1.selectedStepID == .backupTarget)
        }

        // Reopen from fresh SQLite connection -> resumes cleanly at step 9!
        let db2 = try GuildCacheDatabase(path: tempDBURL.path)
        let w2 = SetupWizardController(
            hubKey: "https://solo.ts.net",
            service: soloFake,
            persistence: GRDBSetupPersistenceStore(database: db2)
        )
        await w2.loadAndResume()
        #expect(w2.didResumeFromPersistence == true)
        #expect(w2.selectedStepID == .backupTarget)
        #expect(w2.status(for: .rolesOnDuty) == .done)
        #expect(w2.status(for: .archiveRemote) == .done)
        #expect(w2.archiveTokenInput.isEmpty)
        #expect(w2.backupSecretInput.isEmpty)
    }
}

// MARK: - Suite 5: WP-220 macOS Phase 2 Pages (P14, P15, P23, P24, P25)

@Suite("WP-220 macOS Phase 2 Pages (P14 Analytics, P15 Team Dashboard, P23 Morning Brief, P24 Ledger, P25 Daily Updates)")
struct WP220Phase2PagesTests {
    @Test("WP-220 P14 Analytics & P15 Team Dashboard: velocity, p50/p95, route labels, role scoping, D2 private isolation, active-time on/off")
    @MainActor
    func analyticsAndTeamDashboardBothLocales() async throws {
        // 1. Plain member denied team dashboard / analytics
        let memberStore = makeV6AppStore(roles: [Guildhall_V1_Role.member.protoEnumName])
        let memberAnalytics = AnalyticsViewModel(appStore: memberStore, service: FakeAnalyticsServiceClient())
        #expect(memberAnalytics.canView == false)

        // 2. Executive/Admin sees P14 Analytics with hub / node: / cloud: route labels & p50/p95
        let execStore = makeV6AppStore(roles: [Guildhall_V1_Role.executive.protoEnumName], activeTimeEnabled: true)
        let analyticsVM = AnalyticsViewModel(appStore: execStore, service: FakeAnalyticsServiceClient())
        #expect(analyticsVM.canView == true)
        await analyticsVM.load()
        #expect(analyticsVM.snapshot.queueWaitP50Seconds == 18)
        #expect(analyticsVM.snapshot.queueWaitP95Seconds == 145)
        let routes = analyticsVM.snapshot.routeBreakdown.map(\.routeLabel)
        #expect(routes.contains("hub"))
        #expect(routes.contains(where: { $0.hasPrefix("node: ") }))
        #expect(routes.contains(where: { $0.hasPrefix("cloud: ") }))

        // 3. P15 Team Dashboard: GetToday + GetDrilldown + D2 private-thread filtering + active-time toggle
        let teamVM = TeamDashboardViewModel(appStore: execStore, service: FakeTeamDashboardServiceClient())
        await teamVM.load()
        #expect(teamVM.today.members.count == 2)
        #expect(teamVM.isActiveTimeEnabled == true)
        await teamVM.openDrilldown(subjectID: "mem_alice", isProject: false)
        #expect(teamVM.selectedDrilldown?.sharedThreadIDs == ["thr_shared_1", "thr_shared_2"])

        for locale in [GuildLocale.en, GuildLocale.zhHans] {
            let onText = teamVM.renderedAuditStrings(locale: locale).joined(separator: "\n")
            #expect(!onText.contains("Active time is not recorded on this hub"))
            #expect(!onText.contains("本中枢未记录活跃时间"))
        }

        // Turn off privacy.active_time.enabled -> replaced with exact bilingual text!
        execStore.activeTimeEnabled = false
        #expect(teamVM.isActiveTimeEnabled == false)
        #expect(teamVM.renderedAuditStrings(locale: .en).contains("Active time is not recorded on this hub"))
        #expect(teamVM.renderedAuditStrings(locale: .zhHans).contains("本中枢未记录活跃时间"))
    }

    @Test("WP-220 P23 Morning Brief: daily sections, date nav, and missed-brief 'Run now' recovery")
    @MainActor
    func morningBriefAndMissedRunNow() async throws {
        let store = makeV6AppStore()
        let fake = FakeMorningBriefServiceClient(defaultDate: "2026-12-13", missedByDefault: true)
        let vm = MorningBriefViewModel(appStore: store, date: "2026-12-13", service: fake)
        await vm.load()

        #expect(vm.brief?.isMissed == true)
        #expect(vm.canRunNow == true)
        #expect(vm.renderedAuditStrings(locale: .en).contains("Run now"))
        #expect(vm.renderedAuditStrings(locale: .zhHans).contains("立即运行"))

        let generated = try #require(await vm.runNow())
        #expect(generated.isReady == true)
        #expect(!generated.parsedSections.isEmpty)
        #expect(await fake.generateNowCallCount == 1)
    }

    @Test("WP-220 P24 Ledger: active-time ON by default + permanent WhatIsRecordedCardView + Unlimited default + ZERO Q17 banner; switches to 'Active time is not recorded on this hub' when disabled")
    @MainActor
    func ledgerActiveTimePrivacyCardUnlimitedAndZeroQ17Banner() async throws {
        let store = makeV6AppStore(activeTimeEnabled: true)
        let fake = FakeLedgerServiceClient(date: "2026-12-13")
        let vm = LedgerViewModel(appStore: store, service: fake)
        await vm.load()

        #expect(vm.allBudgetsUnlimited == true)
        #expect(vm.isActiveTimeEnabled == true)

        // Default settings: active-time view + WhatIsRecordedCardView + Unlimited + ZERO Q17 banner + ZERO budget warnings!
        for locale in [GuildLocale.en, GuildLocale.zhHans] {
            let rendered = vm.renderedAuditStrings(locale: locale).joined(separator: "\n")
            let lower = rendered.lowercased()
            #expect(rendered.contains(locale == .zhHans ? "记录哪些内容 / 从不记录哪些内容" : "What is recorded / never recorded"))
            #expect(rendered.contains(locale == .zhHans ? "不限" : "Unlimited"))
            #expect(rendered.contains(locale == .zhHans ? "活跃 185 分钟" : "185 min active"))
            #expect(!rendered.contains("Active time is not recorded on this hub"))
            #expect(!rendered.contains("本中枢未记录活跃时间"))
            #expect(!lower.contains("q17"))
            #expect(!lower.contains("banner until"))
            #expect(!lower.contains("budget.warn"))
            #expect(!lower.contains("budget.banner"))
            #expect(!lower.contains("budget.wait"))
        }

        // Turn privacy.active_time.enabled OFF -> replaced with exact required bilingual string!
        store.activeTimeEnabled = false
        #expect(vm.isActiveTimeEnabled == false)
        let offEn = vm.renderedAuditStrings(locale: .en).joined(separator: "\n")
        let offZh = vm.renderedAuditStrings(locale: .zhHans).joined(separator: "\n")
        #expect(offEn.contains("Active time is not recorded on this hub"))
        #expect(!offEn.contains("185 min active"))
        #expect(offZh.contains("本中枢未记录活跃时间"))
        #expect(!offZh.contains("活跃 185 分钟"))
        // Permanent WhatIsRecordedCardView STILL renders!
        #expect(offEn.contains("What is recorded / never recorded"))
        #expect(offZh.contains("记录哪些内容 / 从不记录哪些内容"))
    }

    @Test("WP-220 P25 Daily Updates: 08:05 personal draft, inline edit, ConfirmDailyUpdate & daily log P3 PR test reports")
    @MainActor
    func dailyLogAndPersonalDailyUpdateConfirm() async throws {
        let store = makeV6AppStore()
        let fake = FakeDailyLogServiceClient(defaultProjectID: "prj_core", defaultDate: "2026-12-13")
        let vm = DailyLogViewModel(appStore: store, projectID: "prj_core", date: "2026-12-13", service: fake)
        await vm.load()

        // Existing daily log + P3 PR test reports preserved
        #expect(vm.entries.contains(where: { $0.kind == "pr_test_report" }))

        // 08:05 personal daily update draft loaded
        let draft = try #require(vm.dailyUpdateDraft)
        #expect(draft.confirmed == false)

        // Inline edit & ConfirmDailyUpdate
        vm.dailyUpdateEditText = "- Shipped WP-188/197/220 macOS views & tests\n- All checks green"
        let confirmed = try #require(await vm.confirmDailyUpdate())
        #expect(confirmed.confirmed == true)
        #expect(confirmed.bodyMarkdown.contains("WP-188/197/220"))
        #expect(await fake.confirmedUpdateCount == 1)
        // Confirmed daily update is mirrored as a daily log note entry!
        #expect(vm.entries.contains(where: { $0.kind == "note" && $0.ref == draft.reportID }))

        // Verify live routing navigation catalog includes P14, P15, P23, P24, P25!
        let adminRoles = MacMemberRoleSet(roleNames: [Guildhall_V1_Role.admin.protoEnumName])
        let navIDs = Set(MacNavigationCatalog.visibleItems(for: adminRoles).flatMap(\.items).map(\.id))
        #expect(navIDs.contains("p14"))
        #expect(navIDs.contains("p15"))
        #expect(navIDs.contains("p23"))
        #expect(navIDs.contains("p24"))
        #expect(navIDs.contains("p25"))
    }
}
