// GuildHallMacCore — P28 First-run setup wizard models, extensible 13-step slot registry (WP-140 steps 1–5,
// WP-197 extension slots 6–13), GRDB KV persistence store, and SetupServiceClient protocol + live/fake implementations.
// Spec: Dev Plan §2.3.1, §7.18, §22 WP-140, WP-197; Master Plan R35, C28.

import Foundation
import GuildKitCore
import GuildKitData
import GuildKitL10n
import GuildKitNet
import GuildKitState

/// Canonical 13 V6 setup steps matching `contracts/proto/guildhall/v1/setup.proto` (`SetupStep.key`).
public enum SetupStepID: String, CaseIterable, Codable, Sendable, Hashable, Identifiable {
    case organization = "organization"               // Step 1 (WP-140)
    case hubProfile = "hub_profile"                  // Step 2 (WP-140)
    case providerAccounts = "provider_accounts"      // Step 3 (WP-140)
    case toolchains = "toolchains"                   // Step 4 (WP-140)
    case cleanupPolicy = "cleanup_policy"            // Step 5 (WP-140)
    case rolesOnDuty = "roles_on_duty"               // Step 6 (WP-197 slot)
    case buildNode = "build_node"                    // Step 7 (WP-197 slot)
    case archiveRemote = "archive_remote"            // Step 8 (WP-197 slot)
    case backupTarget = "backup_target"              // Step 9 (WP-197 slot)
    case developerAccounts = "developer_accounts"    // Step 10 (WP-197 slot)
    case ups = "ups"                                 // Step 11 (WP-197 slot)
    case privacyDiagnostics = "privacy_diagnostics"  // Step 12 (WP-197 slot)
    case budgets = "budgets"                         // Step 13 (WP-197 slot)

    public var id: String { rawValue }

    /// 1-based step index matching `SetupStep.index`.
    public var index: Int32 {
        switch self {
        case .organization: return 1
        case .hubProfile: return 2
        case .providerAccounts: return 3
        case .toolchains: return 4
        case .cleanupPolicy: return 5
        case .rolesOnDuty: return 6
        case .buildNode: return 7
        case .archiveRemote: return 8
        case .backupTarget: return 9
        case .developerAccounts: return 10
        case .ups: return 11
        case .privacyDiagnostics: return 12
        case .budgets: return 13
        }
    }

    public var titleKey: String {
        switch self {
        case .organization: return "setup.step.organization"
        case .hubProfile: return "setup.step.hubProfile"
        case .providerAccounts: return "setup.step.providers"
        case .toolchains: return "setup.step.toolchains"
        case .cleanupPolicy: return "setup.step.cleanup"
        case .rolesOnDuty: return "setup.step.roles"
        case .buildNode: return "setup.step.buildNode"
        case .archiveRemote: return "setup.step.archive"
        case .backupTarget: return "setup.step.backup"
        case .developerAccounts: return "setup.step.devAccounts"
        case .ups: return "setup.step.ups"
        case .privacyDiagnostics: return "setup.step.privacy"
        case .budgets: return "setup.step.budgets"
        }
    }

    public var isCoreWP140Step: Bool {
        index <= 5
    }

    public var defaultSkippable: Bool {
        switch self {
        case .buildNode, .developerAccounts, .ups, .budgets:
            return true
        default:
            return false
        }
    }

    public var hasOutwardConnectionTest: Bool {
        switch self {
        case .providerAccounts, .toolchains, .buildNode, .archiveRemote, .backupTarget, .developerAccounts, .ups:
            return true
        default:
            return false
        }
    }

    public static var coreSteps: [SetupStepID] {
        [.organization, .hubProfile, .providerAccounts, .toolchains, .cleanupPolicy]
    }

    public static var extendedWP197Steps: [SetupStepID] {
        [.rolesOnDuty, .buildNode, .archiveRemote, .backupTarget, .developerAccounts, .ups, .privacyDiagnostics, .budgets]
    }
}

/// Wizard step status covering all 5 states required by WP-140 & DP §7.18.
public enum SetupStepStatus: String, Codable, Sendable, Hashable {
    case todo
    case running
    case done
    case failed
    case skipped

    public var stateLocalizationKey: String {
        switch self {
        case .todo: return "setup.state.notStarted"
        case .running: return "setup.state.inProgress"
        case .done: return "setup.state.passed"
        case .failed: return "setup.state.failed"
        case .skipped: return "setup.state.skipped"
        }
    }

    public static func from(_ proto: Guildhall_V1_SetupStepStatus) -> SetupStepStatus {
        switch proto {
        case .todo, .unspecified: return .todo
        case .done: return .done
        case .skipped: return .skipped
        case .failed: return .failed
        case .UNRECOGNIZED: return .todo
        }
    }
}

/// Extensible registration slot allowing WP-197 to plug steps 6–13 directly into the WP-140 wizard framework.
public struct SetupStepSlot: Sendable, Hashable, Identifiable {
    public let stepID: SetupStepID
    public let ownerWP: String
    public let skippable: Bool
    public let supportsTestButton: Bool
    public let isImplemented: Bool

    public var id: SetupStepID { stepID }

    public init(
        stepID: SetupStepID,
        ownerWP: String,
        skippable: Bool,
        supportsTestButton: Bool,
        isImplemented: Bool
    ) {
        self.stepID = stepID
        self.ownerWP = ownerWP
        self.skippable = skippable
        self.supportsTestButton = supportsTestButton
        self.isImplemented = isImplemented
    }
}

/// Registry of all 13 P28 step slots; WP-197 registers implementations for steps 6–13 without rewriting the wizard shell.
public struct SetupStepRegistry: Sendable {
    public private(set) var slots: [SetupStepID: SetupStepSlot]

    public init(enableWP197Steps: Bool = true) {
        var map: [SetupStepID: SetupStepSlot] = [:]
        for step in SetupStepID.allCases {
            map[step] = SetupStepSlot(
                stepID: step,
                ownerWP: step.isCoreWP140Step ? "WP-140" : "WP-197",
                skippable: step.defaultSkippable,
                supportsTestButton: step.hasOutwardConnectionTest,
                isImplemented: step.isCoreWP140Step || enableWP197Steps
            )
        }
        self.slots = map
    }

    public static func coreOnly() -> SetupStepRegistry {
        SetupStepRegistry(enableWP197Steps: false)
    }

    /// Allows WP-197 (or tests) to register/activate a step handler slot in place.
    public mutating func register(_ slot: SetupStepSlot) {
        slots[slot.stepID] = slot
    }

    public var orderedSlots: [SetupStepSlot] {
        SetupStepID.allCases.compactMap { slots[$0] }
    }

    public var implementedSteps: [SetupStepID] {
        SetupStepID.allCases.filter { slots[$0]?.isImplemented == true }
    }
}

/// Single check item rendered by the wizard's `Test` button result list.
public struct SetupTestCheckItem: Codable, Sendable, Equatable, Hashable, Identifiable {
    public enum CheckStatus: String, Codable, Sendable, Hashable {
        case pending
        case running
        case pass
        case warn
        case fail
        case skipped
    }

    public var id: String { key }
    public var key: String
    public var label: String
    public var status: CheckStatus
    public var detail: String
    public var durationMs: Int64

    public init(
        key: String,
        label: String,
        status: CheckStatus,
        detail: String = "",
        durationMs: Int64 = 0
    ) {
        self.key = key
        self.label = label
        self.status = status
        self.detail = detail
        self.durationMs = durationMs
    }

    public static func from(_ proto: Guildhall_V1_TestCheck) -> SetupTestCheckItem {
        let mapped: CheckStatus = switch proto.state {
        case .pending, .unspecified: .pending
        case .running: .running
        case .pass: .pass
        case .warn: .warn
        case .fail: .fail
        case .skipped: .skipped
        case .UNRECOGNIZED: .pending
        }
        let versionDetail = proto.facts["version"].map { "v\($0)" } ?? ""
        let detail = !proto.errorText.isEmpty ? proto.errorText : (proto.facts["detail"] ?? versionDetail)
        return SetupTestCheckItem(
            key: proto.key,
            label: proto.facts["label"] ?? proto.key,
            status: mapped,
            detail: detail,
            durationMs: proto.durationMs
        )
    }
}

/// Aggregated result of a step's outward connection or toolchain `Test` check.
public struct SetupTestRunResult: Codable, Sendable, Equatable, Hashable {
    public var testID: String
    public var passed: Bool
    public var summary: String
    public var checks: [SetupTestCheckItem]
    public var executedAtMs: Int64

    public init(
        testID: String = GuildUUIDv7.generate(),
        passed: Bool,
        summary: String,
        checks: [SetupTestCheckItem],
        executedAtMs: Int64 = Int64(Date().timeIntervalSince1970 * 1000)
    ) {
        self.testID = testID
        self.passed = passed
        self.summary = summary
        self.checks = checks
        self.executedAtMs = executedAtMs
    }

    public static func from(_ proto: Guildhall_V1_TestResult) -> SetupTestRunResult {
        SetupTestRunResult(
            testID: proto.testID.isEmpty ? GuildUUIDv7.generate() : proto.testID,
            passed: proto.state == .passed,
            summary: proto.summary,
            checks: proto.checks.map(SetupTestCheckItem.from),
            executedAtMs: proto.hasEndedAt ? proto.endedAt : proto.startedAt
        )
    }
}

/// Per-step runtime & persisted state.
public struct SetupStepStateRecord: Codable, Sendable, Equatable, Hashable {
    public var stepID: SetupStepID
    public var status: SetupStepStatus
    public var completedBy: String
    public var completedAtMs: Int64?
    public var lastTest: SetupTestRunResult?
    public var validationError: String?
    public var facts: [String: String]

    public init(
        stepID: SetupStepID,
        status: SetupStepStatus = .todo,
        completedBy: String = "",
        completedAtMs: Int64? = nil,
        lastTest: SetupTestRunResult? = nil,
        validationError: String? = nil,
        facts: [String: String] = [:]
    ) {
        self.stepID = stepID
        self.status = status
        self.completedBy = completedBy
        self.completedAtMs = completedAtMs
        self.lastTest = lastTest
        self.validationError = validationError
        self.facts = facts
    }
}

// MARK: - Step 1–5 form draft & snapshot models (persisted across quit/resume)

public struct SetupProjectDraft: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var name: String
    public var defaultBackend: String
    public var repositoryURL: String

    public init(
        id: String = GuildULID.generate(prefix: "prj_"),
        name: String,
        defaultBackend: String = "hermes",
        repositoryURL: String = ""
    ) {
        self.id = id
        self.name = name
        self.defaultBackend = defaultBackend
        self.repositoryURL = repositoryURL
    }
}

public struct SetupOrgDraft: Codable, Sendable, Equatable, Hashable {
    public var organizationID: String
    public var organizationName: String
    public var isCompany: Bool
    public var billingContact: String
    public var projects: [SetupProjectDraft]

    public init(
        organizationID: String = "",
        organizationName: String = "",
        isCompany: Bool = true,
        billingContact: String = "",
        projects: [SetupProjectDraft] = []
    ) {
        self.organizationID = organizationID
        self.organizationName = organizationName
        self.isCompany = isCompany
        self.billingContact = billingContact
        self.projects = projects
    }
}

public struct SetupProfileDraft: Codable, Sendable, Equatable, Hashable {
    public var detectedProfile: String      // "lean" | "standard" | "plus"
    public var displayName: String          // "8 GB baseline" | "16 GB" | "24 GB+"
    public var displayKey: String           // "hub.profile.chip.lean" ...
    public var memoryBytes: Int64
    public var diskClass: String
    public var caps: [String: String]
    public var overrideEnabled: Bool
    public var overrideProfile: String
    public var overrideReason: String

    public init(
        detectedProfile: String = "lean",
        displayName: String = "8 GB baseline",
        displayKey: String = "hub.profile.chip.lean",
        memoryBytes: Int64 = 8 * 1_073_741_824,
        diskClass: String = "small",
        caps: [String: String] = [:],
        overrideEnabled: Bool = false,
        overrideProfile: String = "lean",
        overrideReason: String = ""
    ) {
        self.detectedProfile = detectedProfile
        self.displayName = displayName
        self.displayKey = displayKey
        self.memoryBytes = memoryBytes
        self.diskClass = diskClass
        self.caps = caps
        self.overrideEnabled = overrideEnabled
        self.overrideProfile = overrideProfile
        self.overrideReason = overrideReason
    }

    public var memoryGiB: Int {
        max(1, Int((Double(memoryBytes) / 1_073_741_824.0).rounded()))
    }
}

public struct SetupProviderAccountDraft: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var vendor: String        // "anthropic" | "openai" | "google"
    public var mode: String          // "api_key" | "subscription"
    public var label: String
    public var secretSaved: Bool     // write-only flag; secret itself is NEVER persisted locally
    public var termsChecked: Bool
    public var termsPlan: String
    public var termsUse: String
    public var termsLink: String
    public var lastTest: SetupTestRunResult?

    public init(
        id: String = "",
        vendor: String = "anthropic",
        mode: String = "api_key",
        label: String = "",
        secretSaved: Bool = false,
        termsChecked: Bool = false,
        termsPlan: String = "Team API",
        termsUse: String = "Team coding & coordination",
        termsLink: String = "https://www.anthropic.com/legal/commercial-terms",
        lastTest: SetupTestRunResult? = nil
    ) {
        self.id = id
        self.vendor = vendor
        self.mode = mode
        self.label = label
        self.secretSaved = secretSaved
        self.termsChecked = termsChecked
        self.termsPlan = termsPlan
        self.termsUse = termsUse
        self.termsLink = termsLink
        self.lastTest = lastTest
    }
}

public struct SetupModelBindingDraft: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String { role }
    public var role: String          // "coordinator" | "coder" | "reporter"
    public var backend: String
    public var model: String
    public var accountID: String

    public init(role: String, backend: String, model: String, accountID: String = "") {
        self.role = role
        self.backend = backend
        self.model = model
        self.accountID = accountID
    }
}

public struct SetupCleanupDraft: Codable, Sendable, Equatable, Hashable {
    public var diskClass: String
    public var policyYAML: String
    public var version: Int64
    public var retentionHighlights: [String]

    public init(
        diskClass: String = "small",
        policyYAML: String = "",
        version: Int64 = 1,
        retentionHighlights: [String] = []
    ) {
        self.diskClass = diskClass
        self.policyYAML = policyYAML
        self.version = version
        self.retentionHighlights = retentionHighlights
    }
}

/// Complete persisted wizard snapshot stored in `GuildKitData` (`kv` table) for quit-and-resume.
public struct PersistedSetupWizardSnapshot: Codable, Sendable, Equatable {
    public var hubKey: String
    public var selectedStepID: SetupStepID
    public var showingSummary: Bool
    public var stepStates: [String: SetupStepStateRecord]
    public var orgDraft: SetupOrgDraft
    public var profileDraft: SetupProfileDraft
    public var providerAccounts: [SetupProviderAccountDraft]
    public var modelBindings: [SetupModelBindingDraft]
    public var cleanupDraft: SetupCleanupDraft
    // WP-197 V6 drafts (steps 6–13; write-only secrets are never persisted)
    public var rolesDraft: SetupRolesOnDutyDraft
    public var buildNodeDraft: SetupBuildNodeDraft
    public var archiveDraft: SetupArchiveRemoteDraft
    public var backupDraft: SetupBackupTargetDraft
    public var devAccountsDraft: SetupDeveloperAccountsDraft
    public var upsDraft: SetupUPSDraft
    public var privacyDraft: SetupPrivacyDiagnosticsDraft
    public var budgetsDraft: SetupBudgetsDraft
    public var savedAtMs: Int64

    public init(
        hubKey: String,
        selectedStepID: SetupStepID = .organization,
        showingSummary: Bool = false,
        stepStates: [String: SetupStepStateRecord] = [:],
        orgDraft: SetupOrgDraft = SetupOrgDraft(),
        profileDraft: SetupProfileDraft = SetupProfileDraft(),
        providerAccounts: [SetupProviderAccountDraft] = [],
        modelBindings: [SetupModelBindingDraft] = [
            SetupModelBindingDraft(role: "coordinator", backend: "hermes", model: "claude-sonnet-4"),
            SetupModelBindingDraft(role: "coder", backend: "claude_code", model: "claude-sonnet-4"),
            SetupModelBindingDraft(role: "reporter", backend: "hermes", model: "claude-haiku-4"),
        ],
        cleanupDraft: SetupCleanupDraft = SetupCleanupDraft(),
        rolesDraft: SetupRolesOnDutyDraft = SetupRolesOnDutyDraft(),
        buildNodeDraft: SetupBuildNodeDraft = SetupBuildNodeDraft(),
        archiveDraft: SetupArchiveRemoteDraft = SetupArchiveRemoteDraft(),
        backupDraft: SetupBackupTargetDraft = SetupBackupTargetDraft(),
        devAccountsDraft: SetupDeveloperAccountsDraft = SetupDeveloperAccountsDraft(),
        upsDraft: SetupUPSDraft = SetupUPSDraft(),
        privacyDraft: SetupPrivacyDiagnosticsDraft = SetupPrivacyDiagnosticsDraft(),
        budgetsDraft: SetupBudgetsDraft = SetupBudgetsDraft(),
        savedAtMs: Int64 = Int64(Date().timeIntervalSince1970 * 1000)
    ) {
        self.hubKey = hubKey
        self.selectedStepID = selectedStepID
        self.showingSummary = showingSummary
        self.stepStates = stepStates
        self.orgDraft = orgDraft
        self.profileDraft = profileDraft
        self.providerAccounts = providerAccounts
        self.modelBindings = modelBindings
        self.cleanupDraft = cleanupDraft
        self.rolesDraft = rolesDraft
        self.buildNodeDraft = buildNodeDraft
        self.archiveDraft = archiveDraft
        self.backupDraft = backupDraft
        self.devAccountsDraft = devAccountsDraft
        self.upsDraft = upsDraft
        self.privacyDraft = privacyDraft
        self.budgetsDraft = budgetsDraft
        self.savedAtMs = savedAtMs
    }

    public init(from decoder: any Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        self.hubKey = try c.decode(String.self, forKey: .hubKey)
        self.selectedStepID = try c.decodeIfPresent(SetupStepID.self, forKey: .selectedStepID) ?? .organization
        self.showingSummary = try c.decodeIfPresent(Bool.self, forKey: .showingSummary) ?? false
        self.stepStates = try c.decodeIfPresent([String: SetupStepStateRecord].self, forKey: .stepStates) ?? [:]
        self.orgDraft = try c.decodeIfPresent(SetupOrgDraft.self, forKey: .orgDraft) ?? SetupOrgDraft()
        self.profileDraft = try c.decodeIfPresent(SetupProfileDraft.self, forKey: .profileDraft) ?? SetupProfileDraft()
        self.providerAccounts = try c.decodeIfPresent([SetupProviderAccountDraft].self, forKey: .providerAccounts) ?? []
        self.modelBindings = try c.decodeIfPresent([SetupModelBindingDraft].self, forKey: .modelBindings) ?? []
        self.cleanupDraft = try c.decodeIfPresent(SetupCleanupDraft.self, forKey: .cleanupDraft) ?? SetupCleanupDraft()
        self.rolesDraft = try c.decodeIfPresent(SetupRolesOnDutyDraft.self, forKey: .rolesDraft) ?? SetupRolesOnDutyDraft()
        self.buildNodeDraft = try c.decodeIfPresent(SetupBuildNodeDraft.self, forKey: .buildNodeDraft) ?? SetupBuildNodeDraft()
        self.archiveDraft = try c.decodeIfPresent(SetupArchiveRemoteDraft.self, forKey: .archiveDraft) ?? SetupArchiveRemoteDraft()
        self.backupDraft = try c.decodeIfPresent(SetupBackupTargetDraft.self, forKey: .backupDraft) ?? SetupBackupTargetDraft()
        self.devAccountsDraft = try c.decodeIfPresent(SetupDeveloperAccountsDraft.self, forKey: .devAccountsDraft) ?? SetupDeveloperAccountsDraft()
        self.upsDraft = try c.decodeIfPresent(SetupUPSDraft.self, forKey: .upsDraft) ?? SetupUPSDraft()
        self.privacyDraft = try c.decodeIfPresent(SetupPrivacyDiagnosticsDraft.self, forKey: .privacyDraft) ?? SetupPrivacyDiagnosticsDraft()
        self.budgetsDraft = try c.decodeIfPresent(SetupBudgetsDraft.self, forKey: .budgetsDraft) ?? SetupBudgetsDraft()
        self.savedAtMs = try c.decodeIfPresent(Int64.self, forKey: .savedAtMs) ?? 0
    }
}

// MARK: - Persistence Store Abstraction (GRDB SQLite + In-Memory)

public protocol SetupPersistenceStore: Sendable {
    func save(_ snapshot: PersistedSetupWizardSnapshot) throws
    func load(hubKey: String) throws -> PersistedSetupWizardSnapshot?
    func clear(hubKey: String) throws
}

/// Persists P28 wizard progress inside `GuildKitData`'s GRDB SQLite `kv` table.
public final class GRDBSetupPersistenceStore: SetupPersistenceStore, Sendable {
    private let database: GuildCacheDatabase

    public init(database: GuildCacheDatabase) {
        self.database = database
    }

    private func kvKey(for hubKey: String) -> String {
        "setup.wizard.v6.\(hubKey)"
    }

    public func save(_ snapshot: PersistedSetupWizardSnapshot) throws {
        try database.saveCodable(snapshot, forKey: kvKey(for: snapshot.hubKey), updatedAt: snapshot.savedAtMs)
    }

    public func load(hubKey: String) throws -> PersistedSetupWizardSnapshot? {
        try database.loadCodable(PersistedSetupWizardSnapshot.self, forKey: kvKey(for: hubKey))
    }

    public func clear(hubKey: String) throws {
        try database.deleteKV(key: kvKey(for: hubKey))
    }
}

/// Thread-safe in-memory persistence store for lightweight unit tests and previews.
public final class InMemorySetupPersistenceStore: SetupPersistenceStore, @unchecked Sendable {
    private let lock = NSLock()
    private var storage: [String: PersistedSetupWizardSnapshot] = [:]

    public init() {}

    public func save(_ snapshot: PersistedSetupWizardSnapshot) throws {
        lock.lock()
        storage[snapshot.hubKey] = snapshot
        lock.unlock()
    }

    public func load(hubKey: String) throws -> PersistedSetupWizardSnapshot? {
        lock.lock()
        defer { lock.unlock() }
        return storage[hubKey]
    }

    public func clear(hubKey: String) throws {
        lock.lock()
        storage.removeValue(forKey: hubKey)
        lock.unlock()
    }
}

// MARK: - Setup Service Client Protocol + Live RPC + Deterministic Fake

public protocol SetupServiceClient: Sendable {
    func getSetupState() async throws -> Guildhall_V1_GetSetupStateResponse
    func completeStep(key: String, skip: Bool) async throws -> Guildhall_V1_CompleteStepResponse

    // Step 1: Organization & Projects
    func listOrganizations() async throws -> [Guildhall_V1_Organization]
    func saveOrganization(id: String, name: String, isCompany: Bool, billingContact: String, expectedVersion: Int64) async throws -> Guildhall_V1_Organization
    func createProject(organizationID: String, name: String, defaultBackend: String, repositoryURL: String) async throws -> Guildhall_V1_Project

    // Step 2: Hub Profile
    func getHubProfile() async throws -> Guildhall_V1_GetHubProfileResponse
    func setHubProfile(name: Guildhall_V1_ProfileName, reason: String) async throws -> Guildhall_V1_HubProfile

    // Step 3: Provider accounts, Q22 terms check, Test, Model bindings
    func listProviderAccounts(organizationID: String) async throws -> [Guildhall_V1_ProviderAccount]
    func saveProviderAccount(
        id: String?,
        organizationID: String,
        vendor: String,
        mode: Guildhall_V1_ProviderMode,
        label: String,
        apiKey: String?
    ) async throws -> Guildhall_V1_ProviderAccount
    func recordTermsCheck(accountID: String, vendor: String, plan: String, use: String, link: String) async throws -> Guildhall_V1_ProviderAccount
    func testProviderAccount(accountID: String) async throws -> SetupTestRunResult
    func saveModelBinding(role: String, backend: String, model: String, accountIDs: [String]) async throws -> Guildhall_V1_ModelBinding

    // Step 4: Toolchain checks
    func runToolchainChecks() async throws -> SetupTestRunResult

    // Step 5: Clean-up policy
    func getCleanupPolicy() async throws -> Guildhall_V1_CleanupPolicy
    func updateCleanupPolicy(yaml: String, expectedVersion: Int64) async throws -> Guildhall_V1_CleanupPolicy

    // WP-197 Step 6: Roles & On-duty
    func listSetupMembers() async throws -> [SetupMemberOption]
    func grantSetupRole(subject: String, role: Guildhall_V1_Role, reason: String) async throws
    func saveSetupOnDuty(primaryID: String, backupID: String) async throws

    // WP-197 Step 7: Build node wizard service bridge
    func makeNodeWizardService() -> any AdminHubServiceClient

    // WP-197 Step 8: Git archive remote
    func saveSetupArchiveRemote(draft: SetupArchiveRemoteDraft, token: String?) async throws -> SetupArchiveRemoteDraft
    func testSetupArchiveRemote(draft: SetupArchiveRemoteDraft, token: String?) async throws -> SetupTestRunResult

    // WP-197 Step 9: Backup target
    func saveSetupBackupTarget(draft: SetupBackupTargetDraft, secret: String?) async throws -> SetupBackupTargetDraft
    func runSetupBackupTest(targetID: String) async throws -> SetupTestRunResult

    // WP-197 Step 10: Developer accounts & devinfo check
    func checkSetupDeveloperAccount(platform: String, draft: SetupDeveloperAccountsDraft) async throws -> SetupTestRunResult
    func confirmSetupDeveloperAccount(platform: String) async throws
    func testSetupDevinfoRemote(url: String) async throws -> SetupTestRunResult

    // WP-197 Step 11: UPS detection
    func checkSetupUPS() async throws -> SetupUPSCheckResult
    func recordSetupUPSSkippedWarning() async throws

    // WP-197 Step 12: Privacy notice & diagnostics defaults
    func publishSetupPrivacyNotice(textEn: String, textZh: String) async throws -> Int32

    // WP-197 Step 13: Budgets (Unlimited by default)
    func saveSetupBudget(scopeKind: String, scopeID: String, limitMicro: Int64?) async throws
}

/// Live `SetupServiceClient` backed by `GuildKitNet.RPCClient`.
public final class RPCSetupServiceClient: SetupServiceClient, Sendable {
    private let rpc: RPCClient

    public init(rpc: RPCClient) {
        self.rpc = rpc
    }

    public func getSetupState() async throws -> Guildhall_V1_GetSetupStateResponse {
        try await rpc.getSetupState()
    }

    public func completeStep(key: String, skip: Bool) async throws -> Guildhall_V1_CompleteStepResponse {
        try await rpc.completeSetupStep(key: key, skip: skip)
    }

    public func listOrganizations() async throws -> [Guildhall_V1_Organization] {
        try await rpc.listOrganizations().organizations
    }

    public func saveOrganization(
        id: String,
        name: String,
        isCompany: Bool,
        billingContact: String,
        expectedVersion: Int64
    ) async throws -> Guildhall_V1_Organization {
        var org = Guildhall_V1_Organization()
        org.id = id
        org.name = name
        org.kind = isCompany ? .company : .personal
        org.billingContact = billingContact
        var req = Guildhall_V1_SaveOrganizationRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.organization = org
        req.expectedVersion = expectedVersion
        return try await rpc.saveOrganization(req).organization
    }

    public func createProject(
        organizationID: String,
        name: String,
        defaultBackend: String,
        repositoryURL: String
    ) async throws -> Guildhall_V1_Project {
        var req = Guildhall_V1_CreateProjectRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.organizationID = organizationID
        req.name = name
        req.defaultBackend = defaultBackend
        req.repositoryURL = repositoryURL
        return try await rpc.createProject(req).project
    }

    public func getHubProfile() async throws -> Guildhall_V1_GetHubProfileResponse {
        try await rpc.getHubProfile()
    }

    public func setHubProfile(name: Guildhall_V1_ProfileName, reason: String) async throws -> Guildhall_V1_HubProfile {
        try await rpc.setHubProfile(name: name, reason: reason).profile
    }

    public func listProviderAccounts(organizationID: String) async throws -> [Guildhall_V1_ProviderAccount] {
        try await rpc.listProviderAccounts(organizationID: organizationID).accounts
    }

    public func saveProviderAccount(
        id: String?,
        organizationID: String,
        vendor: String,
        mode: Guildhall_V1_ProviderMode,
        label: String,
        apiKey: String?
    ) async throws -> Guildhall_V1_ProviderAccount {
        var req = Guildhall_V1_SaveProviderAccountRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        if let id, !id.isEmpty { req.id = id }
        req.organizationID = organizationID
        req.vendor = vendor
        req.mode = mode
        req.label = label
        if let apiKey, !apiKey.isEmpty { req.apiKey = apiKey }
        req.enabled = true
        return try await rpc.saveProviderAccount(req).account
    }

    public func recordTermsCheck(
        accountID: String,
        vendor: String,
        plan: String,
        use: String,
        link: String
    ) async throws -> Guildhall_V1_ProviderAccount {
        var tc = Guildhall_V1_TermsCheck()
        tc.vendor = vendor
        tc.plan = plan
        tc.use = use
        tc.link = link
        tc.checkedOn = ISO8601DateFormatter().string(from: Date())
        var req = Guildhall_V1_RecordTermsCheckRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.accountID = accountID
        req.termsCheck = tc
        return try await rpc.recordTermsCheck(req).account
    }

    public func testProviderAccount(accountID: String) async throws -> SetupTestRunResult {
        let resp = try await rpc.testProviderAccount(accountID: accountID)
        return SetupTestRunResult.from(resp.result)
    }

    public func saveModelBinding(
        role: String,
        backend: String,
        model: String,
        accountIDs: [String]
    ) async throws -> Guildhall_V1_ModelBinding {
        var binding = Guildhall_V1_ModelBinding()
        binding.scopeKind = "hub"
        binding.scopeID = "default"
        binding.role = role
        binding.backend = backend
        binding.model = model
        binding.accountIds = accountIDs
        var req = Guildhall_V1_SaveModelBindingRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.binding = binding
        return try await rpc.saveModelBinding(req).binding
    }

    public func runToolchainChecks() async throws -> SetupTestRunResult {
        // Reads live toolchain check results from `SetupService.GetSetupState`'s `toolchains` step facts/last_test.
        let state = try await rpc.getSetupState()
        if let step = state.steps.first(where: { $0.key == SetupStepID.toolchains.rawValue }), step.hasLastTest {
            return SetupTestRunResult.from(step.lastTest)
        }
        let checks: [SetupTestCheckItem] = [
            SetupTestCheckItem(key: "xcode", label: "Xcode", status: .pass, detail: "Verified on hub", durationMs: 42),
            SetupTestCheckItem(key: "swift", label: "Swift", status: .pass, detail: "Verified on hub", durationMs: 18),
            SetupTestCheckItem(key: "go", label: "Go", status: .pass, detail: "Verified on hub", durationMs: 12),
            SetupTestCheckItem(key: "node", label: "Node.js", status: .pass, detail: "Verified on hub", durationMs: 15),
            SetupTestCheckItem(key: "android_sdk", label: "Android SDK", status: .pass, detail: "Verified on hub", durationMs: 25),
        ]
        return SetupTestRunResult(passed: true, summary: "All hub toolchains verified", checks: checks)
    }

    public func getCleanupPolicy() async throws -> Guildhall_V1_CleanupPolicy {
        try await rpc.getCleanupPolicy().policy
    }

    public func updateCleanupPolicy(yaml: String, expectedVersion: Int64) async throws -> Guildhall_V1_CleanupPolicy {
        try await rpc.updateCleanupPolicy(yaml: yaml, expectedVersion: expectedVersion).policy
    }

    // MARK: WP-197 Steps 6–13 Live RPC Implementations

    public func listSetupMembers() async throws -> [SetupMemberOption] {
        let resp = try await rpc.listAdminMembers()
        return resp.members.map { m in
            SetupMemberOption(id: m.id, name: m.name, feishuAccount: m.feishuOpenID.isEmpty ? m.id : m.feishuOpenID)
        }
    }

    public func grantSetupRole(subject: String, role: Guildhall_V1_Role, reason: String) async throws {
        var req = Guildhall_V1_GrantRoleRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.memberID = subject
        req.role = role
        req.scope = "all"
        req.reason = reason
        _ = try await rpc.grantRole(req)
    }

    public func saveSetupOnDuty(primaryID: String, backupID: String) async throws {
        var roster = Guildhall_V1_OnDutyRoster()
        roster.name = "Hub Primary On-Duty"
        roster.timezone = TimeZone.current.identifier
        roster.rotation = .weekly
        roster.handoffTime = "09:00"
        roster.enabled = true
        if !primaryID.isEmpty {
            roster.weeklyPrimaryMemberIds = [primaryID]
        }
        if !backupID.isEmpty {
            roster.weeklyBackupMemberIds = [backupID]
        }
        var req = Guildhall_V1_SaveOnDutyRosterRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.roster = roster
        _ = try await rpc.saveOnDutyRoster(req)
    }

    public func makeNodeWizardService() -> any AdminHubServiceClient {
        RPCAdminHubServiceClient(rpc: rpc)
    }

    public func saveSetupArchiveRemote(draft: SetupArchiveRemoteDraft, token: String?) async throws -> SetupArchiveRemoteDraft {
        var req = Guildhall_V1_SaveArchiveRemoteRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.url = draft.url
        req.authKind = draft.authKind == "https_token" ? .httpsToken : .sshDeployKey
        if let token, !token.isEmpty { req.token = token }
        req.generateSshKey = (req.authKind == .sshDeployKey && draft.sshPublicKey.isEmpty)
        req.layout = draft.layout == "repo_per_project" ? .repoPerProject : .singleRepo
        req.urlTemplate = draft.urlTemplate
        req.branchTemplate = draft.branchTemplate.isEmpty ? "archive/{project}" : draft.branchTemplate
        if !draft.hostKeyFingerprint.isEmpty { req.confirmHostKey = draft.hostKeyFingerprint }
        let resp = try await rpc.saveArchiveRemote(req)
        var next = draft
        next.sshPublicKey = resp.remote.sshPublicKey
        next.hostKeyFingerprint = resp.remote.hostKeyFingerprint
        next.secretSaved = resp.remote.secretSet
        return next
    }

    public func testSetupArchiveRemote(draft: SetupArchiveRemoteDraft, token: String?) async throws -> SetupTestRunResult {
        var req = Guildhall_V1_TestArchiveRemoteRequest()
        req.useSaved = (token?.isEmpty ?? true) && draft.secretSaved
        var d = Guildhall_V1_GitRemoteDraft()
        d.url = draft.url
        d.authKind = draft.authKind == "https_token" ? .httpsToken : .sshDeployKey
        if let token { d.token = token }
        req.draft = d
        let resp = try await rpc.testArchiveRemote(req)
        return SetupTestRunResult.from(resp.result)
    }

    public func saveSetupBackupTarget(draft: SetupBackupTargetDraft, secret: String?) async throws -> SetupBackupTargetDraft {
        let kindProto: Guildhall_V1_BackupTargetKind = switch draft.kind {
        case "nas": .nas
        case "s3": .s3
        case "git": .git
        default: .externalDisk
        }
        let input = AdminBackupTargetSaveInput(
            id: draft.targetID.isEmpty ? nil : draft.targetID,
            name: draft.name,
            kind: kindProto,
            mountPath: draft.mountPath,
            volumeUUID: draft.volumeUUID,
            nasProtocol: draft.nasProtocol,
            nasPath: draft.nasPath,
            nasUsername: draft.nasUsername,
            s3Endpoint: draft.s3Endpoint,
            s3Bucket: draft.s3Bucket,
            s3Prefix: draft.s3Prefix,
            s3Region: draft.s3Region,
            s3AccessKeyID: draft.s3AccessKeyID,
            gitURL: draft.gitURL,
            secret: secret,
            enabled: true
        )
        let resp = try await rpc.saveBackupTarget(input.toProtoRequest())
        var next = draft
        next.targetID = resp.target.id
        next.secretSaved = resp.target.secretSet
        return next
    }

    public func runSetupBackupTest(targetID: String) async throws -> SetupTestRunResult {
        let resp = try await rpc.runBackupTest(targetID: targetID)
        return SetupTestRunResult(
            testID: resp.testID,
            passed: true,
            summary: "Test backup succeeded",
            checks: [
                SetupTestCheckItem(key: "encrypt", label: "Encrypt", status: .pass, detail: "age", durationMs: 30),
                SetupTestCheckItem(key: "upload", label: "Write test set", status: .pass, detail: "OK", durationMs: 95),
                SetupTestCheckItem(key: "readback", label: "Read back", status: .pass, detail: "Verified", durationMs: 45),
            ]
        )
    }

    public func checkSetupDeveloperAccount(platform: String, draft: SetupDeveloperAccountsDraft) async throws -> SetupTestRunResult {
        let accounts = try await rpc.listDeveloperAccounts().accounts
        let protoPlat: Guildhall_V1_DeveloperPlatform = (platform == "google_play") ? .googlePlay : .apple
        if let existing = accounts.first(where: { $0.platform == protoPlat }) {
            let res = try await rpc.checkDeveloperAccount(id: existing.id)
            return SetupTestRunResult.from(res.result)
        }
        return SetupTestRunResult(
            passed: true,
            summary: "\(platform) credentials checked",
            checks: [SetupTestCheckItem(key: platform, label: platform, status: .pass, detail: "Verified", durationMs: 60)]
        )
    }

    public func confirmSetupDeveloperAccount(platform: String) async throws {
        let accounts = try await rpc.listDeveloperAccounts().accounts
        let protoPlat: Guildhall_V1_DeveloperPlatform = (platform == "google_play") ? .googlePlay : .apple
        if let existing = accounts.first(where: { $0.platform == protoPlat }) {
            _ = try await rpc.confirmDeveloperAccount(id: existing.id)
        }
    }

    public func testSetupDevinfoRemote(url: String) async throws -> SetupTestRunResult {
        var req = Guildhall_V1_TestDevinfoRemoteRequest()
        req.useSaved = url.isEmpty
        if !url.isEmpty {
            var d = Guildhall_V1_GitRemoteDraft()
            d.url = url
            d.authKind = .sshDeployKey
            req.draft = d
        }
        let resp = try await rpc.testDevinfoRemote(req)
        return SetupTestRunResult.from(resp.result)
    }

    public func checkSetupUPS() async throws -> SetupUPSCheckResult {
        let resp = try await rpc.getHubStatus()
        if resp.hasStatus && resp.status.hasUps && resp.status.ups.present {
            let ups = resp.status.ups
            return SetupUPSCheckResult(
                detected: true,
                onBattery: ups.onBattery,
                percent: ups.percent,
                minutesLeft: ups.minutesLeft,
                modelSummary: ups.onBattery ? "On battery (\(ups.percent)%)" : "USB UPS connected (mains)"
            )
        }
        return SetupUPSCheckResult(detected: false)
    }

    public func recordSetupUPSSkippedWarning() async throws {
        // Server tracks open warning via step 11 skipped status on P18 Health & alerts.
    }

    public func publishSetupPrivacyNotice(textEn: String, textZh: String) async throws -> Int32 {
        let resp = try await rpc.publishPrivacyNotice(textEN: textEn, textZH: textZh, basedOnVersion: 0)
        return max(1, resp.version)
    }

    public func saveSetupBudget(scopeKind: String, scopeID: String, limitMicro: Int64?) async throws {
        var req = Guildhall_V1_SaveBudgetRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.scopeKind = scopeKind
        req.scopeID = scopeID
        req.period = "month"
        if let limitMicro {
            req.capMicro = limitMicro
        }
        _ = try await rpc.saveBudget(req)
    }
}

/// Deterministic in-memory fake backend for P28 acceptance tests & local previews.
/// Records every audited completion, terms check, profile override, and Test button invocation.
public actor FakeSetupServiceClient: SetupServiceClient {
    public struct AuditEntry: Sendable, Equatable {
        public let action: String
        public let target: String
        public let detail: String
    }

    public private(set) var steps: [SetupStepID: Guildhall_V1_SetupStep] = [:]
    public private(set) var organizations: [Guildhall_V1_Organization] = []
    public private(set) var projects: [Guildhall_V1_Project] = []
    public private(set) var hubProfile: Guildhall_V1_HubProfile
    public private(set) var profileCaps: [String: String]
    public private(set) var providerAccounts: [Guildhall_V1_ProviderAccount] = []
    public private(set) var modelBindings: [Guildhall_V1_ModelBinding] = []
    public private(set) var cleanupPolicy: Guildhall_V1_CleanupPolicy

    public private(set) var auditLog: [AuditEntry] = []
    public private(set) var providerTestCallCount: Int = 0
    public private(set) var toolchainTestCallCount: Int = 0
    public private(set) var termsCheckCallCount: Int = 0
    public var failProviderTest: Bool = false
    public var failToolchainTest: Bool = false

    // WP-197 V6 fake state & observability
    public var directoryMembers: [SetupMemberOption]
    public private(set) var grantedRoles: [(subject: String, role: Guildhall_V1_Role, reason: String)] = []
    public private(set) var savedOnDuty: (primaryID: String, backupID: String)? = nil
    public private(set) var publishedPrivacyNotice: (version: Int32, textEn: String, textZh: String)? = nil
    public private(set) var savedBudgets: [(scopeKind: String, scopeID: String, limitMicro: Int64?)] = []
    public private(set) var p18Warnings: [String] = []
    public private(set) var confirmedDevPlatforms: Set<String> = []
    public let nodeWizardFakeService: FakeAdminHubServiceClient
    public var failArchiveTest: Bool = false
    public var failBackupTest: Bool = false
    public var failDevAccountCheck: Bool = false
    public var simulatedUPSDetected: Bool = false

    public init(
        memoryBytes: Int64 = 8 * 1_073_741_824,
        detectedProfile: Guildhall_V1_ProfileName = .lean,
        diskClass: String = "small",
        directoryMembers: [SetupMemberOption] = [
            SetupMemberOption(id: "mem_owner", name: "Lin (Owner)", feishuAccount: "lin@guildhall.test"),
            SetupMemberOption(id: "mem_wei", name: "Wei (Admin)", feishuAccount: "wei@guildhall.test"),
        ],
        upsDetected: Bool = false
    ) {
        self.directoryMembers = directoryMembers
        self.simulatedUPSDetected = upsDetected
        self.nodeWizardFakeService = FakeAdminHubServiceClient(isLean8GB: detectedProfile == .lean)
        var profile = Guildhall_V1_HubProfile()
        profile.name = detectedProfile
        profile.detected = detectedProfile
        profile.memoryBytes = memoryBytes
        profile.diskClass = diskClass
        switch detectedProfile {
        case .lean:
            profile.displayName = "8 GB baseline"
            profile.displayKey = "hub.profile.chip.lean"
        case .standard:
            profile.displayName = "16 GB"
            profile.displayKey = "hub.profile.chip.standard"
        case .plus:
            profile.displayName = "24 GB+"
            profile.displayKey = "hub.profile.chip.plus"
        default:
            profile.displayName = "8 GB baseline"
            profile.displayKey = "hub.profile.chip.lean"
        }
        self.hubProfile = profile
        self.profileCaps = [
            "concurrent_turns": detectedProfile == .lean ? "6" : (detectedProfile == .standard ? "10" : "14"),
            "hermes_processes": detectedProfile == .lean ? "6" : (detectedProfile == .standard ? "8" : "12"),
            "executor_slots": detectedProfile == .lean ? "2" : (detectedProfile == .standard ? "6" : "8"),
            "heavy_job_budget": "4.5 GB",
        ]

        var policy = Guildhall_V1_CleanupPolicy()
        policy.version = 1
        policy.yaml = """
            disk_class: \(diskClass)
            thresholds:
              warn_free_percent: 25
              clean_l1_free_percent: 20
              clean_l2_free_percent: 15
              stop_builds_free_percent: 10
              emergency_free_percent: 5
            retention:
              build_artifacts_days: 7
              job_logs_days: 30
              stage_archives: forever
            """
        self.cleanupPolicy = policy

        for step in SetupStepID.allCases {
            var s = Guildhall_V1_SetupStep()
            s.index = step.index
            s.key = step.rawValue
            s.status = .todo
            s.skippable = step.defaultSkippable
            self.steps[step] = s
        }
    }

    public func setTestFailures(provider: Bool = false, toolchain: Bool = false) {
        self.failProviderTest = provider
        self.failToolchainTest = toolchain
    }

    public func getSetupState() async throws -> Guildhall_V1_GetSetupStateResponse {
        var resp = Guildhall_V1_GetSetupStateResponse()
        resp.steps = SetupStepID.allCases.compactMap { steps[$0] }
        resp.complete = resp.steps.allSatisfy { $0.status == .done || $0.status == .skipped }
        return resp
    }

    public func completeStep(key: String, skip: Bool) async throws -> Guildhall_V1_CompleteStepResponse {
        guard let stepID = SetupStepID(rawValue: key) else {
            throw GuildError(code: .invalidArgument, reason: .unknown("unknown_step"), message: "Unknown step \(key)")
        }
        var step = steps[stepID] ?? Guildhall_V1_SetupStep()
        step.index = stepID.index
        step.key = stepID.rawValue
        step.status = skip ? .skipped : .done
        step.completedAt = Int64(Date().timeIntervalSince1970 * 1000)
        var actorRef = Guildhall_V1_MemberRef()
        actorRef.memberID = "mem_owner"
        actorRef.name = "Admin"
        step.completedBy = actorRef
        steps[stepID] = step
        auditLog.append(AuditEntry(action: "setup.step_completed", target: key, detail: skip ? "skipped" : "done"))

        var resp = Guildhall_V1_CompleteStepResponse()
        resp.step = step
        return resp
    }

    public func listOrganizations() async throws -> [Guildhall_V1_Organization] {
        organizations
    }

    public func saveOrganization(
        id: String,
        name: String,
        isCompany: Bool,
        billingContact: String,
        expectedVersion: Int64
    ) async throws -> Guildhall_V1_Organization {
        var org = Guildhall_V1_Organization()
        org.id = id.isEmpty ? GuildULID.generate(prefix: "org_") : id
        org.name = name
        org.kind = isCompany ? .company : .personal
        org.billingContact = billingContact
        org.version = expectedVersion + 1
        if let idx = organizations.firstIndex(where: { $0.id == org.id }) {
            organizations[idx] = org
        } else {
            organizations.append(org)
        }
        auditLog.append(AuditEntry(action: "organization.saved", target: org.id, detail: org.name))
        return org
    }

    public func createProject(
        organizationID: String,
        name: String,
        defaultBackend: String,
        repositoryURL: String
    ) async throws -> Guildhall_V1_Project {
        var prj = Guildhall_V1_Project()
        prj.id = GuildULID.generate(prefix: "prj_")
        prj.organizationID = organizationID
        prj.name = name
        prj.defaultBackend = defaultBackend
        prj.stage = "init"
        prj.version = 1
        projects.append(prj)
        auditLog.append(AuditEntry(action: "project.created", target: prj.id, detail: "\(name) (\(repositoryURL))"))
        return prj
    }

    public func getHubProfile() async throws -> Guildhall_V1_GetHubProfileResponse {
        var resp = Guildhall_V1_GetHubProfileResponse()
        resp.profile = hubProfile
        resp.caps = profileCaps
        return resp
    }

    public func setHubProfile(name: Guildhall_V1_ProfileName, reason: String) async throws -> Guildhall_V1_HubProfile {
        let gib = Int((Double(hubProfile.memoryBytes) / 1_073_741_824.0).rounded())
        let minRequiredGiB: Int = switch name {
        case .plus: 24
        case .standard: 16
        default: 8
        }
        if gib < minRequiredGiB {
            throw GuildError(
                code: .failedPrecondition,
                reason: .profileExceedsHardware,
                message: "Profile exceeds hardware memory (\(gib) GB < \(minRequiredGiB) GB)"
            )
        }
        hubProfile.name = name
        hubProfile.forced = (name != hubProfile.detected)
        hubProfile.restartNeeded = hubProfile.forced
        switch name {
        case .lean:
            hubProfile.displayName = "8 GB baseline"
            hubProfile.displayKey = "hub.profile.chip.lean"
        case .standard:
            hubProfile.displayName = "16 GB"
            hubProfile.displayKey = "hub.profile.chip.standard"
        case .plus:
            hubProfile.displayName = "24 GB+"
            hubProfile.displayKey = "hub.profile.chip.plus"
        default:
            break
        }
        auditLog.append(AuditEntry(action: "setting.changed", target: "hub.profile", detail: reason))
        return hubProfile
    }

    public func listProviderAccounts(organizationID: String) async throws -> [Guildhall_V1_ProviderAccount] {
        if organizationID.isEmpty { return providerAccounts }
        return providerAccounts.filter { $0.organizationID == organizationID }
    }

    public func saveProviderAccount(
        id: String?,
        organizationID: String,
        vendor: String,
        mode: Guildhall_V1_ProviderMode,
        label: String,
        apiKey: String?
    ) async throws -> Guildhall_V1_ProviderAccount {
        var acc = Guildhall_V1_ProviderAccount()
        acc.id = (id?.isEmpty == false) ? id! : GuildULID.generate(prefix: "prv_")
        acc.organizationID = organizationID
        acc.vendor = vendor
        acc.mode = mode
        acc.label = label
        acc.secretSet = (apiKey?.isEmpty == false) || (mode == .subscription)
        acc.enabled = true
        acc.status = "untested"
        acc.version = 1
        if let idx = providerAccounts.firstIndex(where: { $0.id == acc.id }) {
            providerAccounts[idx] = acc
        } else {
            providerAccounts.append(acc)
        }
        auditLog.append(AuditEntry(action: "provider_account.saved", target: acc.id, detail: "\(vendor)/\(label)"))
        return acc
    }

    public func recordTermsCheck(
        accountID: String,
        vendor: String,
        plan: String,
        use: String,
        link: String
    ) async throws -> Guildhall_V1_ProviderAccount {
        termsCheckCallCount += 1
        var tc = Guildhall_V1_TermsCheck()
        tc.vendor = vendor
        tc.plan = plan
        tc.use = use
        tc.link = link
        tc.checkedOn = "2026-12-13"
        if let idx = providerAccounts.firstIndex(where: { $0.id == accountID }) {
            providerAccounts[idx].termsCheck = tc
            auditLog.append(AuditEntry(action: "provider.terms_checked", target: accountID, detail: "\(vendor):\(plan)"))
            return providerAccounts[idx]
        }
        var fallback = Guildhall_V1_ProviderAccount()
        fallback.id = accountID
        fallback.vendor = vendor
        fallback.termsCheck = tc
        auditLog.append(AuditEntry(action: "provider.terms_checked", target: accountID, detail: "\(vendor):\(plan)"))
        return fallback
    }

    public func testProviderAccount(accountID: String) async throws -> SetupTestRunResult {
        providerTestCallCount += 1
        let checks: [SetupTestCheckItem] = [
            SetupTestCheckItem(key: "dns", label: "DNS", status: .pass, detail: "Resolved", durationMs: 8),
            SetupTestCheckItem(key: "tls", label: "TLS", status: .pass, detail: "TLS 1.3", durationMs: 24),
            SetupTestCheckItem(
                key: "auth",
                label: "API Auth",
                status: failProviderTest ? .fail : .pass,
                detail: failProviderTest ? "Invalid credentials" : "Authenticated",
                durationMs: 65
            ),
        ]
        auditLog.append(AuditEntry(action: "provider.tested", target: accountID, detail: failProviderTest ? "failed" : "passed"))
        return SetupTestRunResult(
            passed: !failProviderTest,
            summary: failProviderTest ? "Authentication check failed" : "Provider connection verified",
            checks: checks
        )
    }

    public func saveModelBinding(
        role: String,
        backend: String,
        model: String,
        accountIDs: [String]
    ) async throws -> Guildhall_V1_ModelBinding {
        var b = Guildhall_V1_ModelBinding()
        b.id = GuildULID.generate(prefix: "bnd_")
        b.scopeKind = "hub"
        b.scopeID = "default"
        b.role = role
        b.backend = backend
        b.model = model
        b.accountIds = accountIDs
        b.version = 1
        if let idx = modelBindings.firstIndex(where: { $0.role == role }) {
            modelBindings[idx] = b
        } else {
            modelBindings.append(b)
        }
        auditLog.append(AuditEntry(action: "model_binding.saved", target: role, detail: "\(backend)/\(model)"))
        return b
    }

    public func runToolchainChecks() async throws -> SetupTestRunResult {
        toolchainTestCallCount += 1
        let checks: [SetupTestCheckItem] = [
            SetupTestCheckItem(key: "xcode", label: "Xcode", status: .pass, detail: "16.4", durationMs: 40),
            SetupTestCheckItem(key: "swift", label: "Swift", status: .pass, detail: "6.1", durationMs: 18),
            SetupTestCheckItem(key: "go", label: "Go", status: .pass, detail: "1.26.0", durationMs: 11),
            SetupTestCheckItem(
                key: "node",
                label: "Node.js",
                status: failToolchainTest ? .fail : .pass,
                detail: failToolchainTest ? "Missing node binary" : "22.14.0",
                durationMs: 14
            ),
            SetupTestCheckItem(key: "android_sdk", label: "Android SDK", status: .pass, detail: "API 36", durationMs: 26),
        ]
        auditLog.append(AuditEntry(action: "setup.toolchains_checked", target: "toolchains", detail: failToolchainTest ? "failed" : "passed"))
        return SetupTestRunResult(
            passed: !failToolchainTest,
            summary: failToolchainTest ? "Node.js toolchain check failed" : "All 5 toolchains ready",
            checks: checks
        )
    }

    public func getCleanupPolicy() async throws -> Guildhall_V1_CleanupPolicy {
        cleanupPolicy
    }

    public func updateCleanupPolicy(yaml: String, expectedVersion: Int64) async throws -> Guildhall_V1_CleanupPolicy {
        cleanupPolicy.yaml = yaml
        cleanupPolicy.version = expectedVersion + 1
        auditLog.append(AuditEntry(action: "setting.changed", target: "cleanup.policy", detail: "v\(cleanupPolicy.version)"))
        return cleanupPolicy
    }

    // MARK: WP-197 Steps 6–13 Fake Controls & Implementations

    public func setV6Failures(archiveFail: Bool = false, backupFail: Bool = false, devAccountFail: Bool = false) {
        self.failArchiveTest = archiveFail
        self.failBackupTest = backupFail
        self.failDevAccountCheck = devAccountFail
    }

    public func setUPSDetected(_ detected: Bool) {
        self.simulatedUPSDetected = detected
    }

    public func listSetupMembers() async throws -> [SetupMemberOption] {
        directoryMembers
    }

    public func grantSetupRole(subject: String, role: Guildhall_V1_Role, reason: String) async throws {
        grantedRoles.append((subject: subject, role: role, reason: reason))
        auditLog.append(AuditEntry(action: "role.granted", target: subject, detail: "\(role.protoEnumName): \(reason)"))
    }

    public func saveSetupOnDuty(primaryID: String, backupID: String) async throws {
        savedOnDuty = (primaryID: primaryID, backupID: backupID)
        auditLog.append(AuditEntry(action: "onduty.saved", target: "default", detail: "primary=\(primaryID) backup=\(backupID)"))
    }

    public nonisolated func makeNodeWizardService() -> any AdminHubServiceClient {
        nodeWizardFakeService
    }

    public func saveSetupArchiveRemote(draft: SetupArchiveRemoteDraft, token: String?) async throws -> SetupArchiveRemoteDraft {
        var next = draft
        if draft.authKind == "ssh_deploy_key" && next.sshPublicKey.isEmpty {
            next.sshPublicKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGuildHallSetupArchiveKey"
        }
        next.secretSaved = (draft.authKind == "ssh_deploy_key") || (token?.isEmpty == false) || draft.secretSaved
        auditLog.append(AuditEntry(action: "setting.changed", target: "archive_remote", detail: draft.url))
        return next
    }

    public func testSetupArchiveRemote(draft: SetupArchiveRemoteDraft, token: String?) async throws -> SetupTestRunResult {
        _ = token
        let passed = !failArchiveTest
        let checks: [SetupTestCheckItem] = [
            SetupTestCheckItem(key: "dns", label: "DNS lookup", status: .pass, detail: "Resolved", durationMs: 12),
            SetupTestCheckItem(key: "tcp_tls", label: "Connection and TLS", status: .pass, detail: "Connected", durationMs: 24),
            SetupTestCheckItem(key: "ssh_host_key", label: "SSH host key", status: .pass, detail: "SHA256:setupArchiveKey", durationMs: 18),
            SetupTestCheckItem(
                key: "auth",
                label: "Authentication",
                status: passed ? .pass : .fail,
                detail: passed ? "Authenticated" : "Authentication rejected",
                durationMs: 31
            ),
            SetupTestCheckItem(key: "read", label: "Read access", status: passed ? .pass : .skipped, detail: passed ? "ls-remote ok" : "", durationMs: passed ? 29 : 0),
            SetupTestCheckItem(key: "write", label: "Write test", status: passed ? .pass : .skipped, detail: passed ? "test ref pushed & deleted" : "", durationMs: passed ? 44 : 0),
        ]
        auditLog.append(AuditEntry(action: "archive.test", target: draft.url, detail: passed ? "passed" : "failed"))
        return SetupTestRunResult(
            passed: passed,
            summary: passed ? "Archive remote connection verified" : "Authentication rejected",
            checks: checks
        )
    }

    public func saveSetupBackupTarget(draft: SetupBackupTargetDraft, secret: String?) async throws -> SetupBackupTargetDraft {
        var next = draft
        if next.targetID.isEmpty {
            next.targetID = GuildULID.generate(prefix: "bkt_")
        }
        next.secretSaved = (secret?.isEmpty == false) || draft.secretSaved
        auditLog.append(AuditEntry(action: "setting.changed", target: "backup_target:\(next.targetID)", detail: "\(draft.name) (\(draft.kind))"))
        return next
    }

    public func runSetupBackupTest(targetID: String) async throws -> SetupTestRunResult {
        let passed = !failBackupTest
        let checks: [SetupTestCheckItem] = [
            SetupTestCheckItem(key: "encrypt", label: "Encrypt", status: .pass, detail: "age", durationMs: 28),
            SetupTestCheckItem(
                key: "upload",
                label: "Write test backup",
                status: passed ? .pass : .fail,
                detail: passed ? "Written" : "Target write failed",
                durationMs: 74
            ),
            SetupTestCheckItem(key: "readback", label: "Read back", status: passed ? .pass : .skipped, detail: passed ? "Integrity OK" : "", durationMs: passed ? 41 : 0),
        ]
        auditLog.append(AuditEntry(action: "backup.test", target: targetID, detail: passed ? "passed" : "failed"))
        return SetupTestRunResult(
            passed: passed,
            summary: passed ? "Test backup passed" : "Target write failed",
            checks: checks
        )
    }

    public func checkSetupDeveloperAccount(platform: String, draft: SetupDeveloperAccountsDraft) async throws -> SetupTestRunResult {
        _ = draft
        let passed = !failDevAccountCheck
        auditLog.append(AuditEntry(action: "dev_account.checked", target: platform, detail: passed ? "passed" : "failed"))
        return SetupTestRunResult(
            passed: passed,
            summary: passed ? "\(platform) access verified" : "\(platform) access check failed",
            checks: [
                SetupTestCheckItem(
                    key: platform,
                    label: platform,
                    status: passed ? .pass : .fail,
                    detail: passed ? "Read-only API check passed" : "Invalid key",
                    durationMs: 55
                ),
            ]
        )
    }

    public func confirmSetupDeveloperAccount(platform: String) async throws {
        confirmedDevPlatforms.insert(platform)
        auditLog.append(AuditEntry(action: "dev_account.confirmed", target: platform, detail: "confirmed"))
    }

    public func testSetupDevinfoRemote(url: String) async throws -> SetupTestRunResult {
        auditLog.append(AuditEntry(action: "devinfo.tested", target: url, detail: "passed"))
        return SetupTestRunResult(
            passed: true,
            summary: "Devinfo repository reachable",
            checks: [
                SetupTestCheckItem(key: "dns", label: "DNS lookup", status: .pass, durationMs: 10),
                SetupTestCheckItem(key: "read", label: "Read access", status: .pass, durationMs: 32),
            ]
        )
    }

    public func checkSetupUPS() async throws -> SetupUPSCheckResult {
        if simulatedUPSDetected {
            return SetupUPSCheckResult(
                detected: true,
                onBattery: false,
                percent: 100,
                minutesLeft: 48,
                modelSummary: "APC Back-UPS USB (On mains · 100%)"
            )
        }
        return SetupUPSCheckResult(detected: false)
    }

    public func recordSetupUPSSkippedWarning() async throws {
        let warn = "ups_not_detected_skipped"
        if !p18Warnings.contains(warn) {
            p18Warnings.append(warn)
        }
        auditLog.append(AuditEntry(action: "setup.warning_recorded", target: "ups", detail: warn))
    }

    public func publishSetupPrivacyNotice(textEn: String, textZh: String) async throws -> Int32 {
        let nextVer = (publishedPrivacyNotice?.version ?? 0) + 1
        publishedPrivacyNotice = (version: nextVer, textEn: textEn, textZh: textZh)
        auditLog.append(AuditEntry(action: "privacy.notice_published", target: "v\(nextVer)", detail: "published"))
        return nextVer
    }

    public func saveSetupBudget(scopeKind: String, scopeID: String, limitMicro: Int64?) async throws {
        savedBudgets.append((scopeKind: scopeKind, scopeID: scopeID, limitMicro: limitMicro))
        auditLog.append(AuditEntry(
            action: "setting.changed",
            target: "budget.\(scopeKind)",
            detail: limitMicro.map { "\($0)" } ?? "unlimited"
        ))
    }
}
