// GuildHallMacCore — P28 First-run setup wizard controller (WP-140 steps 1–5 + WP-197 extensible framework).
// Handles validation, live Test button execution, audited CompleteStep calls, and persistent quit-and-resume.
// Spec: Dev Plan §7.18, §22 WP-140, WP-197; Master Plan R35, C28.

import Foundation
import GuildKitCore
import GuildKitL10n
import GuildKitState
import Observation

@Observable
@MainActor
public final class SetupWizardController {
    public let hubKey: String
    public let service: any SetupServiceClient
    public let persistence: any SetupPersistenceStore
    public var registry: SetupStepRegistry

    public var selectedStepID: SetupStepID = .organization
    public var showingSummary: Bool = false
    public private(set) var stepStates: [SetupStepID: SetupStepStateRecord] = [:]
    public private(set) var didResumeFromPersistence: Bool = false
    public private(set) var resumedAtStepID: SetupStepID?
    public private(set) var isLoading: Bool = false
    public private(set) var isSubmittingStep: Bool = false
    public private(set) var isRunningTest: Bool = false
    public private(set) var globalError: String?

    // Editable step 1–5 drafts
    public var orgDraft: SetupOrgDraft = SetupOrgDraft()
    public var newProjectName: String = ""
    public var newProjectBackend: String = "hermes"
    public var newProjectRepoURL: String = ""

    public var profileDraft: SetupProfileDraft = SetupProfileDraft()

    public var providerAccounts: [SetupProviderAccountDraft] = []
    public var newProviderVendor: String = "anthropic"
    public var newProviderMode: String = "api_key"
    public var newProviderLabel: String = ""
    public var newProviderAPIKey: String = ""   // Write-only in memory; never persisted locally or logged.
    public var modelBindings: [SetupModelBindingDraft] = [
        SetupModelBindingDraft(role: "coordinator", backend: "hermes", model: "claude-sonnet-4"),
        SetupModelBindingDraft(role: "coder", backend: "claude_code", model: "claude-sonnet-4"),
        SetupModelBindingDraft(role: "reporter", backend: "hermes", model: "claude-haiku-4"),
    ]

    public var cleanupDraft: SetupCleanupDraft = SetupCleanupDraft()

    // Editable WP-197 V6 step 6–13 drafts (write-only secret inputs stay in memory only and are NEVER persisted)
    public var rolesDraft: SetupRolesOnDutyDraft = SetupRolesOnDutyDraft()
    public var newExtraExecutiveAccount: String = ""
    public var buildNodeDraft: SetupBuildNodeDraft = SetupBuildNodeDraft()
    public var archiveDraft: SetupArchiveRemoteDraft = SetupArchiveRemoteDraft()
    public var archiveTokenInput: String = ""
    public var backupDraft: SetupBackupTargetDraft = SetupBackupTargetDraft()
    public var backupSecretInput: String = ""
    public var devAccountsDraft: SetupDeveloperAccountsDraft = SetupDeveloperAccountsDraft()
    public var upsDraft: SetupUPSDraft = SetupUPSDraft()
    public var privacyDraft: SetupPrivacyDiagnosticsDraft = SetupPrivacyDiagnosticsDraft()
    public var budgetsDraft: SetupBudgetsDraft = SetupBudgetsDraft()

    public init(
        hubKey: String,
        service: any SetupServiceClient,
        persistence: any SetupPersistenceStore,
        registry: SetupStepRegistry = SetupStepRegistry()
    ) {
        self.hubKey = hubKey
        self.service = service
        self.persistence = persistence
        self.registry = registry

        for step in SetupStepID.allCases {
            stepStates[step] = SetupStepStateRecord(stepID: step, status: .todo)
        }
    }

    /// Number of WP-140 core steps (1–5) marked `.done`.
    public var completedCoreStepCount: Int {
        SetupStepID.coreSteps.filter { status(for: $0) == .done }.count
    }

    public var allCoreStepsComplete: Bool {
        completedCoreStepCount == SetupStepID.coreSteps.count
    }

    /// Number of all implemented steps marked `.done` or `.skipped`.
    public var completedAllStepsCount: Int {
        registry.implementedSteps.filter {
            let st = status(for: $0)
            return st == .done || st == .skipped
        }.count
    }

    public var allStepsComplete: Bool {
        completedAllStepsCount == registry.implementedSteps.count
    }

    /// Open warnings surfaced on the P28 Final Summary page (WP-197 step 3).
    public var openSummaryWarnings: [SetupSummaryWarning] {
        var warnings: [SetupSummaryWarning] = []
        if status(for: .ups) == .skipped || upsDraft.skippedLeavingP18Warning {
            warnings.append(SetupSummaryWarning(stepID: .ups, messageKey: "mac.setup.warning.upsSkipped"))
        }
        if status(for: .buildNode) == .skipped && profileDraft.detectedProfile == "lean" {
            warnings.append(SetupSummaryWarning(stepID: .buildNode, messageKey: "mac.setup.warning.buildNodeSkippedLean"))
        }
        if status(for: .developerAccounts) == .skipped || (status(for: .developerAccounts) == .done && !devAccountsDraft.isAllShippedPlatformsConfirmed) {
            warnings.append(SetupSummaryWarning(stepID: .developerAccounts, messageKey: "mac.setup.warning.devAccountsUnconfirmed"))
        }
        if rolesDraft.isSoloMode {
            warnings.append(SetupSummaryWarning(stepID: .rolesOnDuty, messageKey: "mac.setup.warning.soloModeDelay"))
        }
        return warnings
    }

    public func status(for stepID: SetupStepID) -> SetupStepStatus {
        stepStates[stepID]?.status ?? .todo
    }

    public func stateRecord(for stepID: SetupStepID) -> SetupStepStateRecord {
        stepStates[stepID] ?? SetupStepStateRecord(stepID: stepID, status: .todo)
    }

    public func selectStep(_ stepID: SetupStepID) {
        showingSummary = false
        selectedStepID = stepID
        persistSnapshot()
    }

    public func showSummary() {
        showingSummary = true
        persistSnapshot()
    }

    // MARK: - Bootstrap & Quit-and-Resume Reconciliation

    /// Restores persisted wizard progress from `GuildKitData` (if any), reconciles with `SetupService.GetSetupState`,
    /// loads step 1/2/3/5 defaults from the hub, and positions the user at the first incomplete step.
    public func loadAndResume() async {
        isLoading = true
        globalError = nil
        defer { isLoading = false }

        // 1. Restore locally persisted snapshot (quit-and-resume support).
        if let saved = try? persistence.load(hubKey: hubKey) {
            restore(from: saved)
            didResumeFromPersistence = true
        }

        // 2. Reconcile authoritative server setup state.
        do {
            let serverState = try await service.getSetupState()
            for protoStep in serverState.steps {
                guard let id = SetupStepID(rawValue: protoStep.key) else { continue }
                let serverStatus = SetupStepStatus.from(protoStep.status)
                var current = stateRecord(for: id)
                // Server done/skipped/failed always wins; preserve local done if fake/server hasn't synced yet.
                if serverStatus == .done || serverStatus == .skipped || serverStatus == .failed {
                    current.status = serverStatus
                    if protoStep.hasCompletedBy {
                        current.completedBy = protoStep.completedBy.name
                    }
                    if protoStep.hasCompletedAt {
                        current.completedAtMs = protoStep.completedAt
                    }
                    if protoStep.hasLastTest {
                        current.lastTest = SetupTestRunResult.from(protoStep.lastTest)
                    }
                }
                if !protoStep.facts.isEmpty {
                    current.facts.merge(protoStep.facts) { _, new in new }
                }
                stepStates[id] = current
            }
        } catch {
            globalError = error.localizedDescription
        }

        // 3. Load initial step 1, 2, 3, 5 data if drafts are empty.
        await hydrateStepDataFromHub()

        // 4. Resume at the first incomplete implemented step (steps 1–5 in coreOnly mode, 1–13 in full V6 mode).
        let activeSteps = registry.implementedSteps
        if let firstIncomplete = activeSteps.first(where: {
            let st = status(for: $0)
            return st != .done && st != .skipped
        }) {
            selectedStepID = firstIncomplete
            showingSummary = false
            if didResumeFromPersistence || completedAllStepsCount > 0 {
                resumedAtStepID = firstIncomplete
            }
        } else {
            showingSummary = true
            resumedAtStepID = nil
        }

        persistSnapshot()
    }

    private func hydrateStepDataFromHub() async {
        if orgDraft.organizationName.isEmpty,
           let orgs = try? await service.listOrganizations(),
           let first = orgs.first
        {
            orgDraft.organizationID = first.id
            orgDraft.organizationName = first.name
            orgDraft.isCompany = (first.kind != .personal)
            orgDraft.billingContact = first.billingContact
        }

        if let profResp = try? await service.getHubProfile(), profResp.hasProfile {
            let p = profResp.profile
            let key = profileSlug(from: p.detected == .unspecified ? p.name : p.detected)
            profileDraft.detectedProfile = key
            profileDraft.displayName = p.displayName.isEmpty ? defaultProfileDisplayName(key) : p.displayName
            profileDraft.displayKey = p.displayKey.isEmpty ? "hub.profile.chip.\(key)" : p.displayKey
            profileDraft.memoryBytes = p.memoryBytes > 0 ? p.memoryBytes : profileDraft.memoryBytes
            profileDraft.diskClass = p.diskClass.isEmpty ? "small" : p.diskClass
            profileDraft.caps = profResp.caps
            if !profileDraft.overrideEnabled {
                profileDraft.overrideProfile = key
            }
        }

        if providerAccounts.isEmpty,
           let accounts = try? await service.listProviderAccounts(organizationID: orgDraft.organizationID),
           !accounts.isEmpty
        {
            providerAccounts = accounts.map { acc in
                SetupProviderAccountDraft(
                    id: acc.id,
                    vendor: acc.vendor,
                    mode: acc.mode == .subscription ? "subscription" : "api_key",
                    label: acc.label,
                    secretSaved: acc.secretSet,
                    termsChecked: acc.hasTermsCheck && !acc.termsCheck.checkedOn.isEmpty,
                    termsPlan: acc.hasTermsCheck ? acc.termsCheck.plan : "Team API",
                    termsUse: acc.hasTermsCheck ? acc.termsCheck.use : "Team coding & coordination",
                    termsLink: acc.hasTermsCheck ? acc.termsCheck.link : "",
                    lastTest: acc.hasLastTest ? SetupTestRunResult.from(acc.lastTest) : nil
                )
            }
        }

        if cleanupDraft.policyYAML.isEmpty,
           let policy = try? await service.getCleanupPolicy()
        {
            cleanupDraft.diskClass = profileDraft.diskClass
            cleanupDraft.policyYAML = policy.yaml
            cleanupDraft.version = policy.version
            cleanupDraft.retentionHighlights = Self.retentionPreviewLines(diskClass: profileDraft.diskClass)
        } else if cleanupDraft.retentionHighlights.isEmpty {
            cleanupDraft.retentionHighlights = Self.retentionPreviewLines(diskClass: cleanupDraft.diskClass)
        }

        // Hydrate Step 6 members & 1-account solo mode pre-fill (WP-197 step 1).
        if rolesDraft.availableMembers.isEmpty,
           let members = try? await service.listSetupMembers(),
           !members.isEmpty
        {
            rolesDraft.availableMembers = members
            if rolesDraft.ownerMemberID.isEmpty, let first = members.first {
                rolesDraft.ownerMemberID = first.id
            }
            rolesDraft.applySoloPrefillIfSingleAccount()
        }

        // Hydrate Step 11 initial UPS check.
        if upsDraft.lastCheck == nil, let ups = try? await service.checkSetupUPS() {
            upsDraft.lastCheck = ups
        }
    }

    // MARK: - Step 1 Actions: Organization & Initial Projects

    public func addDraftProject() {
        let trimmed = newProjectName.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return }
        orgDraft.projects.append(SetupProjectDraft(
            name: trimmed,
            defaultBackend: newProjectBackend,
            repositoryURL: newProjectRepoURL.trimmingCharacters(in: .whitespacesAndNewlines)
        ))
        newProjectName = ""
        newProjectRepoURL = ""
        clearValidationError(for: .organization)
        persistSnapshot()
    }

    public func removeDraftProject(id: String) {
        orgDraft.projects.removeAll { $0.id == id }
        persistSnapshot()
    }

    @discardableResult
    public func completeStep1Organization(locale: GuildLocale) async -> Bool {
        let orgName = orgDraft.organizationName.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !orgName.isEmpty else {
            setValidationError(MacL10n.string("mac.setup.s1.validationOrg", locale: locale), for: .organization)
            return false
        }
        guard !orgDraft.projects.isEmpty else {
            setValidationError(MacL10n.string("mac.setup.s1.validationProject", locale: locale), for: .organization)
            return false
        }

        return await runAuditedStep(.organization) {
            let savedOrg = try await self.service.saveOrganization(
                id: self.orgDraft.organizationID,
                name: orgName,
                isCompany: self.orgDraft.isCompany,
                billingContact: self.orgDraft.billingContact.trimmingCharacters(in: .whitespacesAndNewlines),
                expectedVersion: 0
            )
            self.orgDraft.organizationID = savedOrg.id

            var createdProjects: [SetupProjectDraft] = []
            for draft in self.orgDraft.projects {
                let prj = try await self.service.createProject(
                    organizationID: savedOrg.id,
                    name: draft.name,
                    defaultBackend: draft.defaultBackend,
                    repositoryURL: draft.repositoryURL
                )
                createdProjects.append(SetupProjectDraft(
                    id: prj.id,
                    name: prj.name,
                    defaultBackend: prj.defaultBackend,
                    repositoryURL: draft.repositoryURL
                ))
            }
            self.orgDraft.projects = createdProjects
        }
    }

    // MARK: - Step 2 Actions: Hub Profile Detection Result

    @discardableResult
    public func completeStep2HubProfile(locale: GuildLocale) async -> Bool {
        let targetSlug = profileDraft.overrideEnabled ? profileDraft.overrideProfile : profileDraft.detectedProfile
        let targetProto = protoProfileName(from: targetSlug)

        if profileDraft.overrideEnabled {
            let reason = profileDraft.overrideReason.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !reason.isEmpty else {
                setValidationError(MacL10n.string("mac.setup.s2.reasonRequired", locale: locale), for: .hubProfile)
                return false
            }
            let minRequiredGiB: Int = switch targetProto {
            case .plus: 24
            case .standard: 16
            default: 8
            }
            if profileDraft.memoryGiB < minRequiredGiB {
                let msg = MacL10n.string(
                    "hub.profile.exceedsHardware",
                    locale: locale,
                    args: [String(profileDraft.memoryGiB), defaultProfileDisplayName(targetSlug)]
                )
                setValidationError(msg, for: .hubProfile)
                return false
            }
        }

        return await runAuditedStep(.hubProfile) {
            if self.profileDraft.overrideEnabled {
                let updated = try await self.service.setHubProfile(
                    name: targetProto,
                    reason: self.profileDraft.overrideReason.trimmingCharacters(in: .whitespacesAndNewlines)
                )
                self.profileDraft.displayName = updated.displayName
                self.profileDraft.displayKey = updated.displayKey
            }
        }
    }

    // MARK: - Step 3 Actions: Provider Accounts, Q22 Terms Check, Test Button, Model Bindings

    @discardableResult
    public func saveNewProviderAccount(locale: GuildLocale) async -> SetupProviderAccountDraft? {
        let label = newProviderLabel.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !label.isEmpty else {
            setValidationError(MacL10n.string("mac.setup.s3.validationAccount", locale: locale), for: .providerAccounts)
            return nil
        }
        let modeProto: Guildhall_V1_ProviderMode = (newProviderMode == "subscription") ? .subscription : .apiKey
        do {
            let saved = try await service.saveProviderAccount(
                id: nil,
                organizationID: orgDraft.organizationID,
                vendor: newProviderVendor,
                mode: modeProto,
                label: label,
                apiKey: modeProto == .apiKey ? newProviderAPIKey : nil
            )
            // Clear write-only secret from memory immediately after RPC submission (§16.11).
            newProviderAPIKey = ""
            newProviderLabel = ""

            let draft = SetupProviderAccountDraft(
                id: saved.id,
                vendor: saved.vendor,
                mode: saved.mode == .subscription ? "subscription" : "api_key",
                label: saved.label,
                secretSaved: saved.secretSet,
                termsChecked: false,
                termsPlan: modeProto == .subscription ? "Team Subscription" : "API Usage",
                termsUse: "Team coding & coordination",
                termsLink: defaultTermsURL(for: saved.vendor)
            )
            providerAccounts.append(draft)
            // Link default model bindings to the first saved account if unbound.
            for idx in modelBindings.indices where modelBindings[idx].accountID.isEmpty {
                modelBindings[idx].accountID = draft.id
            }
            clearValidationError(for: .providerAccounts)
            persistSnapshot()
            return draft
        } catch {
            setValidationError(error.localizedDescription, for: .providerAccounts)
            return nil
        }
    }

    public func setVendorTermsChecked(accountID: String, checked: Bool) async {
        guard let idx = providerAccounts.firstIndex(where: { $0.id == accountID }) else { return }
        providerAccounts[idx].termsChecked = checked
        if checked {
            let acc = providerAccounts[idx]
            do {
                _ = try await service.recordTermsCheck(
                    accountID: acc.id,
                    vendor: acc.vendor,
                    plan: acc.termsPlan,
                    use: acc.termsUse,
                    link: acc.termsLink
                )
                clearValidationError(for: .providerAccounts)
            } catch {
                providerAccounts[idx].termsChecked = false
                setValidationError(error.localizedDescription, for: .providerAccounts)
            }
        }
        persistSnapshot()
    }

    @discardableResult
    public func runProviderConnectionTest(accountID: String) async -> SetupTestRunResult? {
        guard let idx = providerAccounts.firstIndex(where: { $0.id == accountID }) else { return nil }
        isRunningTest = true
        setStepStatus(.running, for: .providerAccounts)
        defer { isRunningTest = false }

        do {
            let result = try await service.testProviderAccount(accountID: accountID)
            providerAccounts[idx].lastTest = result
            var record = stateRecord(for: .providerAccounts)
            record.lastTest = result
            record.status = result.passed ? .todo : .failed
            record.validationError = result.passed ? nil : result.summary
            stepStates[.providerAccounts] = record
            persistSnapshot()
            return result
        } catch {
            var record = stateRecord(for: .providerAccounts)
            record.status = .failed
            record.validationError = error.localizedDescription
            stepStates[.providerAccounts] = record
            persistSnapshot()
            return nil
        }
    }

    @discardableResult
    public func completeStep3Providers(locale: GuildLocale) async -> Bool {
        guard !providerAccounts.isEmpty else {
            setValidationError(MacL10n.string("mac.setup.s3.validationAccount", locale: locale), for: .providerAccounts)
            return false
        }
        guard providerAccounts.allSatisfy(\.termsChecked) else {
            setValidationError(MacL10n.string("mac.setup.s3.validationTerms", locale: locale), for: .providerAccounts)
            return false
        }
        guard providerAccounts.contains(where: { $0.lastTest?.passed == true }) else {
            setValidationError(MacL10n.string("mac.setup.s3.validationTest", locale: locale), for: .providerAccounts)
            return false
        }

        return await runAuditedStep(.providerAccounts) {
            for binding in self.modelBindings {
                let ids = binding.accountID.isEmpty
                    ? self.providerAccounts.map(\.id)
                    : [binding.accountID]
                _ = try await self.service.saveModelBinding(
                    role: binding.role,
                    backend: binding.backend,
                    model: binding.model,
                    accountIDs: ids
                )
            }
        }
    }

    // MARK: - Step 4 Actions: Toolchain Checks (Live Test Button)

    @discardableResult
    public func runToolchainCheckTest() async -> SetupTestRunResult? {
        isRunningTest = true
        setStepStatus(.running, for: .toolchains)
        defer { isRunningTest = false }

        do {
            let result = try await service.runToolchainChecks()
            var record = stateRecord(for: .toolchains)
            record.lastTest = result
            record.status = result.passed ? .todo : .failed
            record.validationError = result.passed ? nil : result.summary
            stepStates[.toolchains] = record
            persistSnapshot()
            return result
        } catch {
            var record = stateRecord(for: .toolchains)
            record.status = .failed
            record.validationError = error.localizedDescription
            stepStates[.toolchains] = record
            persistSnapshot()
            return nil
        }
    }

    @discardableResult
    public func completeStep4Toolchains(locale: GuildLocale) async -> Bool {
        guard let lastTest = stateRecord(for: .toolchains).lastTest else {
            setValidationError(MacL10n.string("mac.setup.s4.validationRun", locale: locale), for: .toolchains)
            return false
        }
        guard lastTest.passed else {
            setValidationError(MacL10n.string("mac.setup.s4.validationFailed", locale: locale), for: .toolchains)
            return false
        }
        return await runAuditedStep(.toolchains) {}
    }

    // MARK: - Step 5 Actions: Clean-up Policy

    @discardableResult
    public func completeStep5CleanupPolicy(locale: GuildLocale) async -> Bool {
        let yaml = cleanupDraft.policyYAML.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !yaml.isEmpty else {
            setValidationError(MacL10n.string("mac.setup.s5.validationYAML", locale: locale), for: .cleanupPolicy)
            return false
        }
        return await runAuditedStep(.cleanupPolicy) {
            let updated = try await self.service.updateCleanupPolicy(
                yaml: yaml,
                expectedVersion: self.cleanupDraft.version
            )
            self.cleanupDraft.yamlUpdated(updated)
        }
    }

    // MARK: - WP-197 Step 6 Actions: Roles & On-duty

    public func addExtraExecutiveAccount() {
        let trimmed = newExtraExecutiveAccount.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return }
        if !rolesDraft.extraExecutiveAccounts.contains(trimmed) {
            rolesDraft.extraExecutiveAccounts.append(trimmed)
        }
        newExtraExecutiveAccount = ""
        persistSnapshot()
    }

    @discardableResult
    public func completeStep6RolesAndOnDuty(locale: GuildLocale) async -> Bool {
        if rolesDraft.isSoloMode {
            rolesDraft.applySoloPrefillIfSingleAccount()
        }
        guard rolesDraft.ownerConfirmed && !rolesDraft.ownerMemberID.isEmpty else {
            setValidationError(MacL10n.string("mac.setup.s6.validationOwner", locale: locale), for: .rolesOnDuty)
            return false
        }
        return await runAuditedStep(.rolesOnDuty) {
            for sa in self.rolesDraft.superAdminIDs where !sa.isEmpty {
                try await self.service.grantSetupRole(subject: sa, role: .superAdmin, reason: "P28 first-run setup")
            }
            for adm in self.rolesDraft.adminIDs where !adm.isEmpty {
                try await self.service.grantSetupRole(subject: adm, role: .admin, reason: "P28 first-run setup")
            }
            for execAccount in self.rolesDraft.allExecutiveAccounts {
                try await self.service.grantSetupRole(subject: execAccount, role: .executive, reason: "P28 executive setup")
            }
            for rm in self.rolesDraft.releaseManagerIDs where !rm.isEmpty {
                try await self.service.grantSetupRole(subject: rm, role: .releaseManager, reason: "P28 first-run setup")
            }
            if !self.rolesDraft.onDutyPrimaryID.isEmpty {
                try await self.service.saveSetupOnDuty(
                    primaryID: self.rolesDraft.onDutyPrimaryID,
                    backupID: self.rolesDraft.onDutyBackupID
                )
            }
        }
    }

    // MARK: - WP-197 Step 7 Actions: Build Node (Skippable, launches WP-190 Wizard)

    public func makeStep7BuildNodeWizard(
        clockProvider: @escaping @Sendable () -> Int64 = { Int64(Date().timeIntervalSince1970 * 1000) }
    ) -> BuildNodeWizardViewModel {
        BuildNodeWizardViewModel(
            service: service.makeNodeWizardService(),
            isSuperAdmin: true,
            clockProvider: clockProvider
        )
    }

    public func recordEnrolledBuildNode(_ node: BuildNodeRecord) {
        if !buildNodeDraft.enrolledNodeIDs.contains(node.id) {
            buildNodeDraft.enrolledNodeIDs.append(node.id)
            buildNodeDraft.enrolledNodeNames.append(node.name)
            persistSnapshot()
        }
    }

    @discardableResult
    public func completeStep7BuildNode(locale: GuildLocale) async -> Bool {
        guard !buildNodeDraft.enrolledNodeIDs.isEmpty else {
            setValidationError(MacL10n.string("mac.setup.s7.validationNode", locale: locale), for: .buildNode)
            return false
        }
        return await runAuditedStep(.buildNode) {}
    }

    // MARK: - WP-197 Step 8 Actions: Git Archive Remote (Test connection MUST pass!)

    @discardableResult
    public func saveAndTestStep8ArchiveRemote(locale: GuildLocale) async -> SetupTestRunResult? {
        let trimmedURL = archiveDraft.url.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmedURL.isEmpty else {
            setValidationError(MacL10n.string("mac.setup.s8.validationURL", locale: locale), for: .archiveRemote)
            return nil
        }
        isRunningTest = true
        setStepStatus(.running, for: .archiveRemote)
        defer { isRunningTest = false }

        do {
            let tokenToUse = archiveTokenInput.isEmpty ? nil : archiveTokenInput
            let saved = try await service.saveSetupArchiveRemote(draft: archiveDraft, token: tokenToUse)
            self.archiveDraft = saved
            let result = try await service.testSetupArchiveRemote(draft: saved, token: tokenToUse)
            self.archiveTokenInput = "" // clear write-only secret from memory
            self.archiveDraft.lastTest = result

            var rec = stateRecord(for: .archiveRemote)
            rec.lastTest = result
            rec.status = result.passed ? .todo : .failed
            rec.validationError = result.passed ? nil : result.summary
            stepStates[.archiveRemote] = rec
            persistSnapshot()
            return result
        } catch {
            var rec = stateRecord(for: .archiveRemote)
            rec.status = .failed
            rec.validationError = error.localizedDescription
            stepStates[.archiveRemote] = rec
            persistSnapshot()
            return nil
        }
    }

    /// Maximum age for a passed connectivity/backup test before Steps 8 and 9 require a fresh test (Dev Plan §2.3.1).
    private static let recentTestMaxAgeMs: Int64 = 3_600_000

    private static func isRecentPassedTest(_ result: SetupTestRunResult?, nowMs: Int64 = Int64(Date().timeIntervalSince1970 * 1000)) -> Bool {
        guard let result, result.passed, result.executedAtMs > 0 else { return false }
        return nowMs - result.executedAtMs <= recentTestMaxAgeMs
    }

    @discardableResult
    public func completeStep8ArchiveRemote(locale: GuildLocale) async -> Bool {
        guard Self.isRecentPassedTest(archiveDraft.lastTest) else {
            setValidationError(MacL10n.string("mac.setup.s8.validationTestRequired", locale: locale), for: .archiveRemote)
            return false
        }
        return await runAuditedStep(.archiveRemote) {}
    }

    // MARK: - WP-197 Step 9 Actions: Backup Target ("Test backup now" MUST pass!)

    @discardableResult
    public func saveAndRunStep9BackupTest(locale: GuildLocale) async -> SetupTestRunResult? {
        let trimmedName = backupDraft.name.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmedName.isEmpty else {
            setValidationError(MacL10n.string("mac.setup.s9.validationName", locale: locale), for: .backupTarget)
            return nil
        }
        isRunningTest = true
        setStepStatus(.running, for: .backupTarget)
        defer { isRunningTest = false }

        do {
            let secretToUse = backupSecretInput.isEmpty ? nil : backupSecretInput
            let saved = try await service.saveSetupBackupTarget(draft: backupDraft, secret: secretToUse)
            self.backupSecretInput = "" // clear write-only secret from memory
            self.backupDraft = saved
            let result = try await service.runSetupBackupTest(targetID: saved.targetID)
            self.backupDraft.lastBackupTest = result

            var rec = stateRecord(for: .backupTarget)
            rec.lastTest = result
            rec.status = result.passed ? .todo : .failed
            rec.validationError = result.passed ? nil : result.summary
            stepStates[.backupTarget] = rec
            persistSnapshot()
            return result
        } catch {
            var rec = stateRecord(for: .backupTarget)
            rec.status = .failed
            rec.validationError = error.localizedDescription
            stepStates[.backupTarget] = rec
            persistSnapshot()
            return nil
        }
    }

    @discardableResult
    public func completeStep9BackupTarget(locale: GuildLocale) async -> Bool {
        guard Self.isRecentPassedTest(backupDraft.lastBackupTest) else {
            setValidationError(MacL10n.string("mac.setup.s9.validationTestRequired", locale: locale), for: .backupTarget)
            return false
        }
        return await runAuditedStep(.backupTarget) {}
    }

    // MARK: - WP-197 Step 10 Actions: Developer Accounts (Skippable; confirmed gate)

    @discardableResult
    public func checkStep10DeveloperAccount(platform: String) async -> SetupTestRunResult? {
        isRunningTest = true
        defer { isRunningTest = false }
        do {
            let res = try await service.checkSetupDeveloperAccount(platform: platform, draft: devAccountsDraft)
            if platform == "apple" {
                devAccountsDraft.appleStatus = res.passed ? "configured" : "failed"
                devAccountsDraft.appleLastError = res.passed ? "" : res.summary
            } else {
                devAccountsDraft.playStatus = res.passed ? "configured" : "failed"
                devAccountsDraft.playLastError = res.passed ? "" : res.summary
            }
            persistSnapshot()
            return res
        } catch {
            if platform == "apple" {
                devAccountsDraft.appleStatus = "failed"
                devAccountsDraft.appleLastError = error.localizedDescription
            } else {
                devAccountsDraft.playStatus = "failed"
                devAccountsDraft.playLastError = error.localizedDescription
            }
            persistSnapshot()
            return nil
        }
    }

    public func confirmStep10DeveloperAccount(platform: String) async {
        do {
            try await service.confirmSetupDeveloperAccount(platform: platform)
            if platform == "apple" {
                devAccountsDraft.appleStatus = "confirmed"
            } else {
                devAccountsDraft.playStatus = "confirmed"
            }
            persistSnapshot()
        } catch {
            setValidationError(error.localizedDescription, for: .developerAccounts)
        }
    }

    @discardableResult
    public func testStep10DevinfoRemote() async -> SetupTestRunResult? {
        isRunningTest = true
        defer { isRunningTest = false }
        do {
            let res = try await service.testSetupDevinfoRemote(url: devAccountsDraft.devinfoRepoURL)
            devAccountsDraft.devinfoLastTest = res
            persistSnapshot()
            return res
        } catch {
            setValidationError(error.localizedDescription, for: .developerAccounts)
            return nil
        }
    }

    @discardableResult
    public func completeStep10DeveloperAccounts(locale: GuildLocale) async -> Bool {
        guard devAccountsDraft.isAllShippedPlatformsConfirmed else {
            setValidationError(MacL10n.string("mac.setup.s10.validationConfirmed", locale: locale), for: .developerAccounts)
            return false
        }
        return await runAuditedStep(.developerAccounts) {}
    }

    // MARK: - WP-197 Step 11 Actions: UPS Detection (Skippable, leaving P18 warning)

    @discardableResult
    public func checkStep11UPS() async -> SetupUPSCheckResult? {
        isRunningTest = true
        defer { isRunningTest = false }
        do {
            let res = try await service.checkSetupUPS()
            upsDraft.lastCheck = res
            if res.detected {
                upsDraft.skippedLeavingP18Warning = false
                clearValidationError(for: .ups)
            }
            persistSnapshot()
            return res
        } catch {
            setValidationError(error.localizedDescription, for: .ups)
            return nil
        }
    }

    @discardableResult
    public func completeStep11UPS(locale: GuildLocale) async -> Bool {
        guard upsDraft.lastCheck?.detected == true else {
            setValidationError(MacL10n.string("mac.setup.s11.notDetected", locale: locale), for: .ups)
            return false
        }
        return await runAuditedStep(.ups) {}
    }

    // MARK: - WP-197 Step 12 Actions: Privacy Notice & Diagnostics Defaults

    @discardableResult
    public func completeStep12PrivacyAndDiagnostics(locale: GuildLocale) async -> Bool {
        let en = privacyDraft.noticeTextEn.trimmingCharacters(in: .whitespacesAndNewlines)
        let zh = privacyDraft.noticeTextZh.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !en.isEmpty && !zh.isEmpty else {
            setValidationError(MacL10n.string("mac.p19.policies.privacyVersions.bothRequired", locale: locale), for: .privacyDiagnostics)
            return false
        }
        return await runAuditedStep(.privacyDiagnostics) {
            let version = try await self.service.publishSetupPrivacyNotice(textEn: en, textZh: zh)
            self.privacyDraft.publishedVersion = version
        }
    }

    // MARK: - WP-197 Step 13 Actions: Budgets (Skippable; Unlimited by default)

    @discardableResult
    public func completeStep13Budgets(locale: GuildLocale) async -> Bool {
        _ = locale
        return await runAuditedStep(.budgets) {
            try await self.service.saveSetupBudget(scopeKind: "organization", scopeID: self.orgDraft.organizationID, limitMicro: self.budgetsDraft.organizationLimitMicro)
            try await self.service.saveSetupBudget(scopeKind: "project", scopeID: self.orgDraft.projects.first?.id ?? "default", limitMicro: self.budgetsDraft.projectLimitMicro)
            try await self.service.saveSetupBudget(scopeKind: "member", scopeID: "default", limitMicro: self.budgetsDraft.memberLimitMicro)
            try await self.service.saveSetupBudget(scopeKind: "thread", scopeID: "default", limitMicro: self.budgetsDraft.threadLimitMicro)
        }
    }

    // MARK: - Extensible Step Completion (supports WP-197 steps 6–13)

    @discardableResult
    public func skipStep(_ stepID: SetupStepID) async -> Bool {
        guard registry.slots[stepID]?.skippable == true else { return false }
        isSubmittingStep = true
        setStepStatus(.running, for: stepID)
        defer { isSubmittingStep = false }
        do {
            if stepID == .ups {
                upsDraft.skippedLeavingP18Warning = true
                try await service.recordSetupUPSSkippedWarning()
            }
            let resp = try await service.completeStep(key: stepID.rawValue, skip: true)
            applyCompletedStepResponse(stepID: stepID, response: resp, fallbackStatus: .skipped)
            advanceAfterCompleting(stepID)
            persistSnapshot()
            return true
        } catch {
            var rec = stateRecord(for: stepID)
            rec.status = .failed
            rec.validationError = error.localizedDescription
            stepStates[stepID] = rec
            persistSnapshot()
            return false
        }
    }

    // MARK: - Internal helpers

    private func runAuditedStep(_ stepID: SetupStepID, work: () async throws -> Void) async -> Bool {
        isSubmittingStep = true
        clearValidationError(for: stepID)
        setStepStatus(.running, for: stepID)
        defer { isSubmittingStep = false }
        do {
            try await work()
            let resp = try await service.completeStep(key: stepID.rawValue, skip: false)
            applyCompletedStepResponse(stepID: stepID, response: resp, fallbackStatus: .done)
            advanceAfterCompleting(stepID)
            persistSnapshot()
            return true
        } catch {
            var rec = stateRecord(for: stepID)
            rec.status = .failed
            rec.validationError = error.localizedDescription
            stepStates[stepID] = rec
            persistSnapshot()
            return false
        }
    }

    private func applyCompletedStepResponse(
        stepID: SetupStepID,
        response: Guildhall_V1_CompleteStepResponse,
        fallbackStatus: SetupStepStatus
    ) {
        var rec = stateRecord(for: stepID)
        if response.hasStep {
            let mapped = SetupStepStatus.from(response.step.status)
            rec.status = (mapped == .todo) ? fallbackStatus : mapped
            if response.step.hasCompletedBy {
                rec.completedBy = response.step.completedBy.name
            }
            if response.step.hasCompletedAt {
                rec.completedAtMs = response.step.completedAt
            }
        } else {
            rec.status = fallbackStatus
            rec.completedAtMs = Int64(Date().timeIntervalSince1970 * 1000)
        }
        rec.validationError = nil
        stepStates[stepID] = rec
    }

    private func advanceAfterCompleting(_ completed: SetupStepID) {
        let activeSteps = registry.implementedSteps
        if let idx = activeSteps.firstIndex(of: completed), idx + 1 < activeSteps.count {
            selectedStepID = activeSteps[idx + 1]
            showingSummary = false
        } else if completed == activeSteps.last {
            showingSummary = true
        }
    }

    private func setStepStatus(_ status: SetupStepStatus, for stepID: SetupStepID) {
        var rec = stateRecord(for: stepID)
        rec.status = status
        stepStates[stepID] = rec
    }

    private func setValidationError(_ message: String, for stepID: SetupStepID) {
        var rec = stateRecord(for: stepID)
        rec.validationError = message
        stepStates[stepID] = rec
        persistSnapshot()
    }

    private func clearValidationError(for stepID: SetupStepID) {
        var rec = stateRecord(for: stepID)
        rec.validationError = nil
        stepStates[stepID] = rec
    }

    public func persistSnapshot() {
        var encodedStates: [String: SetupStepStateRecord] = [:]
        for (k, v) in stepStates {
            encodedStates[k.rawValue] = v
        }
        let snapshot = PersistedSetupWizardSnapshot(
            hubKey: hubKey,
            selectedStepID: selectedStepID,
            showingSummary: showingSummary,
            stepStates: encodedStates,
            orgDraft: orgDraft,
            profileDraft: profileDraft,
            providerAccounts: providerAccounts,
            modelBindings: modelBindings,
            cleanupDraft: cleanupDraft,
            rolesDraft: rolesDraft,
            buildNodeDraft: buildNodeDraft,
            archiveDraft: archiveDraft,
            backupDraft: backupDraft,
            devAccountsDraft: devAccountsDraft,
            upsDraft: upsDraft,
            privacyDraft: privacyDraft,
            budgetsDraft: budgetsDraft,
            savedAtMs: Int64(Date().timeIntervalSince1970 * 1000)
        )
        try? persistence.save(snapshot)
    }

    private func restore(from snapshot: PersistedSetupWizardSnapshot) {
        self.selectedStepID = snapshot.selectedStepID
        self.showingSummary = snapshot.showingSummary
        for (key, rec) in snapshot.stepStates {
            if let id = SetupStepID(rawValue: key) {
                self.stepStates[id] = rec
            }
        }
        self.orgDraft = snapshot.orgDraft
        self.profileDraft = snapshot.profileDraft
        self.providerAccounts = snapshot.providerAccounts
        if !snapshot.modelBindings.isEmpty {
            self.modelBindings = snapshot.modelBindings
        }
        self.cleanupDraft = snapshot.cleanupDraft
        self.rolesDraft = snapshot.rolesDraft
        self.buildNodeDraft = snapshot.buildNodeDraft
        self.archiveDraft = snapshot.archiveDraft
        self.backupDraft = snapshot.backupDraft
        self.devAccountsDraft = snapshot.devAccountsDraft
        self.upsDraft = snapshot.upsDraft
        self.privacyDraft = snapshot.privacyDraft
        self.budgetsDraft = snapshot.budgetsDraft
    }

    private func profileSlug(from proto: Guildhall_V1_ProfileName) -> String {
        switch proto {
        case .lean: return "lean"
        case .standard: return "standard"
        case .plus: return "plus"
        default: return "lean"
        }
    }

    private func protoProfileName(from slug: String) -> Guildhall_V1_ProfileName {
        switch slug {
        case "standard": return .standard
        case "plus": return .plus
        default: return .lean
        }
    }

    private func defaultProfileDisplayName(_ slug: String) -> String {
        switch slug {
        case "standard": return "16 GB"
        case "plus": return "24 GB+"
        default: return "8 GB baseline"
        }
    }

    private func defaultTermsURL(for vendor: String) -> String {
        switch vendor {
        case "openai": return "https://openai.com/policies/business-terms"
        case "google": return "https://ai.google.dev/gemini-api/terms"
        default: return "https://www.anthropic.com/legal/commercial-terms"
        }
    }

    public static func retentionPreviewLines(diskClass: String) -> [String] {
        switch diskClass.lowercased() {
        case "large":
            return [
                "Hourly backups: 24 · Daily: 7 · Weekly: 4",
                "Build artifacts: 14 days · Job logs: 60 days",
                "Stage archives (archive/): kept forever",
            ]
        case "medium":
            return [
                "Hourly backups: 24 · Daily: 7 · Weekly: 4",
                "Build artifacts: 10 days · Job logs: 30 days",
                "Stage archives (archive/): kept forever",
            ]
        default:
            return [
                "Hourly backups: 12 · Daily: 3 · Weekly: 2",
                "Build artifacts: 7 days · Job logs: 30 days",
                "Stage archives (archive/): kept forever",
            ]
        }
    }
}

private extension SetupCleanupDraft {
    mutating func yamlUpdated(_ policy: Guildhall_V1_CleanupPolicy) {
        self.policyYAML = policy.yaml
        self.version = policy.version
    }
}
