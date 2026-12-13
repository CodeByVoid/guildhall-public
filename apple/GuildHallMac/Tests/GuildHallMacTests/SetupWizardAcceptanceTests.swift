// GuildHallMacTests — Acceptance Tests 1 & 2 for P28 First-run setup wizard (WP-140).
// - Acceptance Test 1: End-to-end completion of P28 steps 1–5 in BOTH `en` and `zh-Hans`,
//   verifying todo -> done transitions, Test button checks, Q22 vendor terms check, profile hardware check,
//   audited CompleteStep calls, and WP-197 extensible slot registry.
// - Acceptance Test 2: Quit-and-resume test using real on-disk GRDB SQLite persistence (`GuildCacheDatabase`):
//   complete steps 1–3, stop at step 4, tear down and re-instantiate controller -> resumes cleanly at step 4
//   with steps 1–3 marked `done`.

import Foundation
import GuildHallMacCore
import GuildKitCore
import GuildKitData
import GuildKitL10n
import Testing

@Suite("WP-140 P28 First-Run Setup Acceptance Tests")
struct SetupWizardAcceptanceTests {
    @Test("Acceptance 1: End-to-end completion of P28 steps 1–5 in both en and zh-Hans with Test checks and audited completions")
    @MainActor
    func endToEndSteps1To5BothLocales() async throws {
        for locale in [GuildLocale.en, GuildLocale.zhHans] {
            let fakeService = FakeSetupServiceClient(
                memoryBytes: 8 * 1_073_741_824,
                detectedProfile: .lean,
                diskClass: "small"
            )
            let persistence = InMemorySetupPersistenceStore()
            let controller = SetupWizardController(
                hubKey: "https://guildhall-test-\(locale.rawValue).ts.net",
                service: fakeService,
                persistence: persistence,
                registry: .coreOnly()
            )

            await controller.loadAndResume()
            #expect(controller.selectedStepID == .organization)
            #expect(controller.completedCoreStepCount == 0)
            for step in SetupStepID.coreSteps {
                #expect(controller.status(for: step) == .todo)
                let title = MacL10n.string(step.titleKey, locale: locale)
                #expect(!title.isEmpty && title != step.titleKey)
            }

            // Step 1: Organization & initial projects (verify validation first, then succeed).
            #expect(await controller.completeStep1Organization(locale: locale) == false)
            #expect(controller.stateRecord(for: .organization).validationError != nil)

            controller.orgDraft.organizationName = locale == .zhHans ? "百工坊团队" : "Guild Hall Studio"
            controller.orgDraft.billingContact = "ops@guildhall.test"
            controller.newProjectName = locale == .zhHans ? "核心应用" : "Core App"
            controller.newProjectBackend = "claude_code"
            controller.newProjectRepoURL = "https://github.com/org/core-app"
            controller.addDraftProject()

            #expect(await controller.completeStep1Organization(locale: locale) == true)
            #expect(controller.status(for: .organization) == .done)
            #expect(controller.selectedStepID == .hubProfile)

            // Step 2: Hub profile detection result (8 GB baseline neutral display + refuse override above hardware).
            let profileChipText = MacL10n.string(controller.profileDraft.displayKey, locale: locale)
            if locale == .zhHans {
                #expect(profileChipText == "8 GB 基准")
            } else {
                #expect(profileChipText == "8 GB baseline")
            }

            // Override above hardware (16 GB on 8 GB hub) must fail validation with localized hardware error.
            controller.profileDraft.overrideEnabled = true
            controller.profileDraft.overrideProfile = "standard"
            controller.profileDraft.overrideReason = "Try higher profile"
            #expect(await controller.completeStep2HubProfile(locale: locale) == false)
            #expect(controller.stateRecord(for: .hubProfile).validationError?.contains("8") == true)

            // Confirm detected 8 GB baseline profile.
            controller.profileDraft.overrideEnabled = false
            #expect(await controller.completeStep2HubProfile(locale: locale) == true)
            #expect(controller.status(for: .hubProfile) == .done)
            #expect(controller.selectedStepID == .providerAccounts)

            // Step 3: Provider accounts + Q22 terms check + Test button + model bindings.
            controller.newProviderVendor = "anthropic"
            controller.newProviderMode = "api_key"
            controller.newProviderLabel = "Primary Anthropic"
            controller.newProviderAPIKey = "sk-test-write-only-never-persisted"
            let savedAccount = try #require(await controller.saveNewProviderAccount(locale: locale))
            // Write-only API key must be cleared from memory immediately after save (§16.11).
            #expect(controller.newProviderAPIKey.isEmpty)
            #expect(savedAccount.secretSaved == true)

            // Cannot complete before Q22 terms check & connection test pass.
            #expect(await controller.completeStep3Providers(locale: locale) == false)

            // Record Q22 vendor terms check.
            await controller.setVendorTermsChecked(accountID: savedAccount.id, checked: true)
            #expect(await fakeService.termsCheckCallCount == 1)

            // Failing Test button marks step failed, then passing Test allows completion.
            await fakeService.setTestFailures(provider: true, toolchain: false)
            let failedProviderTest = try #require(await controller.runProviderConnectionTest(accountID: savedAccount.id))
            #expect(failedProviderTest.passed == false)
            #expect(controller.status(for: .providerAccounts) == .failed)
            #expect(await controller.completeStep3Providers(locale: locale) == false)

            await fakeService.setTestFailures(provider: false, toolchain: false)
            let passedProviderTest = try #require(await controller.runProviderConnectionTest(accountID: savedAccount.id))
            #expect(passedProviderTest.passed == true)
            #expect(await fakeService.providerTestCallCount == 2)

            #expect(await controller.completeStep3Providers(locale: locale) == true)
            #expect(controller.status(for: .providerAccounts) == .done)
            #expect(controller.selectedStepID == .toolchains)

            // Step 4: Toolchain checks (live Test button required before completion).
            #expect(await controller.completeStep4Toolchains(locale: locale) == false)

            await fakeService.setTestFailures(provider: false, toolchain: true)
            let failedToolTest = try #require(await controller.runToolchainCheckTest())
            #expect(failedToolTest.passed == false)
            #expect(controller.status(for: .toolchains) == .failed)
            #expect(await controller.completeStep4Toolchains(locale: locale) == false)

            await fakeService.setTestFailures(provider: false, toolchain: false)
            let passedToolTest = try #require(await controller.runToolchainCheckTest())
            #expect(passedToolTest.passed == true)
            #expect(passedToolTest.checks.count == 5)
            #expect(await fakeService.toolchainTestCallCount == 2)

            #expect(await controller.completeStep4Toolchains(locale: locale) == true)
            #expect(controller.status(for: .toolchains) == .done)
            #expect(controller.selectedStepID == .cleanupPolicy)

            // Step 5: Clean-up policy retention preview & YAML confirmation.
            #expect(!controller.cleanupDraft.policyYAML.isEmpty)
            #expect(controller.cleanupDraft.retentionHighlights.contains(where: { $0.contains("archive/") }))
            #expect(await controller.completeStep5CleanupPolicy(locale: locale) == true)
            #expect(controller.status(for: .cleanupPolicy) == .done)
            #expect(controller.showingSummary == true)
            #expect(controller.allCoreStepsComplete == true)

            // Verify every step 1–5 emitted an audited `setup.step_completed` entry in order.
            let completedAudits = await fakeService.auditLog
                .filter { $0.action == "setup.step_completed" }
                .map(\.target)
            #expect(completedAudits == [
                "organization",
                "hub_profile",
                "provider_accounts",
                "toolchains",
                "cleanup_policy",
            ])

            // Verify WP-197 extensible slot registry holds steps 6–13 and supports skipping skippable slots.
            #expect(controller.registry.orderedSlots.count == 13)
            #expect(await controller.skipStep(.buildNode) == true)
            #expect(controller.status(for: .buildNode) == .skipped)
        }
    }

    @Test("Acceptance 2: Quit at step 4 and reopen resumes cleanly at step 4 with steps 1–3 marked done (real SQLite GRDB)")
    @MainActor
    func quitAndResumeAtStep4UsingSQLite() async throws {
        let tempDBURL = FileManager.default.temporaryDirectory
            .appendingPathComponent("wp140-p28-resume-\(UUID().uuidString).sqlite")
        defer { try? FileManager.default.removeItem(at: tempDBURL) }

        let hubKey = "https://guildhall-resume.ts.net"
        let sharedServer = FakeSetupServiceClient(
            memoryBytes: 16 * 1_073_741_824,
            detectedProfile: .standard,
            diskClass: "medium"
        )

        // Session 1: Complete steps 1, 2, 3, land on step 4, then "quit" (tear down controller + DB handle).
        do {
            let db1 = try GuildCacheDatabase(path: tempDBURL.path)
            let store1 = GRDBSetupPersistenceStore(database: db1)
            let wizard1 = SetupWizardController(
                hubKey: hubKey,
                service: sharedServer,
                persistence: store1,
                registry: .coreOnly()
            )
            await wizard1.loadAndResume()

            // Step 1
            wizard1.orgDraft.organizationName = "Acme Robotics"
            wizard1.newProjectName = "Robot Firmware"
            wizard1.addDraftProject()
            #expect(await wizard1.completeStep1Organization(locale: .en) == true)

            // Step 2
            #expect(await wizard1.completeStep2HubProfile(locale: .en) == true)

            // Step 3
            wizard1.newProviderLabel = "Org Anthropic"
            wizard1.newProviderAPIKey = "sk-ant-ephemeral"
            let acc = try #require(await wizard1.saveNewProviderAccount(locale: .en))
            await wizard1.setVendorTermsChecked(accountID: acc.id, checked: true)
            _ = await wizard1.runProviderConnectionTest(accountID: acc.id)
            #expect(await wizard1.completeStep3Providers(locale: .en) == true)

            // Stopped right on step 4 (toolchains).
            #expect(wizard1.selectedStepID == .toolchains)
            #expect(wizard1.status(for: .toolchains) == .todo)
        }

        // Session 2: Fresh SQLite connection + brand-new SetupWizardController after app relaunch.
        let db2 = try GuildCacheDatabase(path: tempDBURL.path)
        let store2 = GRDBSetupPersistenceStore(database: db2)
        let wizard2 = SetupWizardController(
            hubKey: hubKey,
            service: sharedServer,
            persistence: store2,
            registry: .coreOnly()
        )
        await wizard2.loadAndResume()

        #expect(wizard2.didResumeFromPersistence == true)
        #expect(wizard2.selectedStepID == .toolchains)
        #expect(wizard2.resumedAtStepID == .toolchains)
        #expect(wizard2.showingSummary == false)

        // Steps 1–3 remain `done`; step 4 and 5 remain `todo`.
        #expect(wizard2.status(for: .organization) == .done)
        #expect(wizard2.status(for: .hubProfile) == .done)
        #expect(wizard2.status(for: .providerAccounts) == .done)
        #expect(wizard2.status(for: .toolchains) == .todo)
        #expect(wizard2.status(for: .cleanupPolicy) == .todo)

        // Persisted form data survived app quit intact (without leaking write-only API keys).
        #expect(wizard2.orgDraft.organizationName == "Acme Robotics")
        #expect(wizard2.orgDraft.projects.first?.name == "Robot Firmware")
        #expect(wizard2.providerAccounts.first?.label == "Org Anthropic")
        #expect(wizard2.providerAccounts.first?.termsChecked == true)
        #expect(wizard2.newProviderAPIKey.isEmpty)

        // Finish steps 4 and 5 after resuming.
        let toolResult = try #require(await wizard2.runToolchainCheckTest())
        #expect(toolResult.passed == true)
        #expect(await wizard2.completeStep4Toolchains(locale: .zhHans) == true)
        #expect(await wizard2.completeStep5CleanupPolicy(locale: .zhHans) == true)
        #expect(wizard2.allCoreStepsComplete == true)
        #expect(wizard2.showingSummary == true)
    }

    @Test("Step 2 valid profile override records audited setting.changed and WP-197 slots can be plugged into SetupStepRegistry")
    @MainActor
    func profileOverrideAuditAndWP197SlotRegistration() async {
        let server = FakeSetupServiceClient(
            memoryBytes: 16 * 1_073_741_824,
            detectedProfile: .standard,
            diskClass: "medium"
        )
        let wizard = SetupWizardController(
            hubKey: "https://guildhall-override.ts.net",
            service: server,
            persistence: InMemorySetupPersistenceStore(),
            registry: .coreOnly()
        )
        await wizard.loadAndResume()

        // Override 16 GB standard hub down to 8 GB baseline requires a reason and records setting.changed.
        wizard.profileDraft.overrideEnabled = true
        wizard.profileDraft.overrideProfile = "lean"
        wizard.profileDraft.overrideReason = ""
        #expect(await wizard.completeStep2HubProfile(locale: .en) == false)

        wizard.profileDraft.overrideReason = "Testing 8 GB baseline caps"
        #expect(await wizard.completeStep2HubProfile(locale: .en) == true)
        #expect(wizard.status(for: .hubProfile) == .done)
        #expect(wizard.profileDraft.displayName == "8 GB baseline")

        let audits = await server.auditLog
        #expect(audits.contains(where: { $0.action == "setting.changed" && $0.target == "hub.profile" }))
        #expect(audits.contains(where: { $0.action == "setup.step_completed" && $0.target == "hub_profile" }))

        // WP-197 can plug step 8 (`archive_remote`) directly into SetupStepRegistry without touching wizard shell.
        #expect(wizard.registry.slots[.archiveRemote]?.isImplemented == false)
        wizard.registry.register(SetupStepSlot(
            stepID: .archiveRemote,
            ownerWP: "WP-197",
            skippable: false,
            supportsTestButton: true,
            isImplemented: true
        ))
        #expect(wizard.registry.slots[.archiveRemote]?.isImplemented == true)
    }
}
