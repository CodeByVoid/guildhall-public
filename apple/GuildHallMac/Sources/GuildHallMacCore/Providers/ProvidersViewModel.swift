// GuildHallMacCore — ViewModel for P19 › Providers and models (WP-145).

import Foundation
import GuildKitCore
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Observation

@Observable
@MainActor
public final class ProvidersViewModel {
    public let appStore: AppStore
    private let service: any ProvidersServiceClient

    public var accounts: [ProviderAccountItem] = []
    public var bindings: [ModelBindingItem] = []
    public var activeLoginSession: ProviderLoginSession?
    public var lastTestOutcomeByAccountID: [String: ProviderTestOutcome] = [:]

    // New/edit account form fields
    public var draftVendor: String = "anthropic"
    public var draftMode: Guildhall_V1_ProviderMode = .apiKey
    public var draftLabel: String = ""
    public var draftAPIKey: String = ""

    // Q22 Terms check form fields
    public var termsTargetAccount: ProviderAccountItem?
    public var termsPlan: String = ""
    public var termsUse: String = ""
    public var termsLink: String = ""

    // New/edit model binding form fields
    public var bindingScopeKind: String = "project"
    public var bindingScopeID: String = "prj_core"
    public var bindingRole: String = "coder"
    public var bindingBackend: String = "claude_code"
    public var bindingModel: String = "claude-sonnet-4-5"
    public var bindingEffort: String = "medium"
    public var bindingAccountID: String = ""

    public private(set) var isLoading: Bool = false
    public private(set) var isMutating: Bool = false
    public var errorMessage: String?

    public init(appStore: AppStore, service: (any ProvidersServiceClient)? = nil) {
        self.appStore = appStore
        if let service {
            self.service = service
        } else if let rpc = appStore.rpcClient {
            self.service = RPCProvidersServiceClient(rpc: rpc)
        } else {
            self.service = FakeProvidersServiceClient()
        }
        if let firstProject = appStore.projectStore.projects.first?.id {
            self.bindingScopeID = firstProject
        }
    }

    public var isReadOnly: Bool {
        !MacMemberRoleSet.from(
            member: appStore.currentMember,
            effectiveRoleNames: appStore.effectiveRoleNames,
            isOwner: appStore.isOwner
        ).isAdmin
    }

    public func load() async {
        isLoading = true
        errorMessage = nil
        defer { isLoading = false }
        do {
            let loadedAccounts = try await service.listAccounts(organizationID: "")
            let loadedBindings = try await service.listModelBindings(scopeKind: "", scopeID: "")
            self.accounts = loadedAccounts
            self.bindings = loadedBindings
            if bindingAccountID.isEmpty {
                bindingAccountID = loadedAccounts.first?.id ?? ""
            }
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    @discardableResult
    public func saveNewAccount() async -> ProviderAccountItem? {
        guard !isReadOnly else { return nil }
        let label = draftLabel.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !label.isEmpty else {
            errorMessage = "Enter an account label."
            return nil
        }
        isMutating = true
        errorMessage = nil
        defer { isMutating = false }
        do {
            let saved = try await service.saveAccount(
                id: nil,
                organizationID: "org_default",
                vendor: draftVendor,
                mode: draftMode,
                label: label,
                apiKey: draftMode == .apiKey ? draftAPIKey : nil,
                enabled: true,
                expectedVersion: 0
            )
            accounts.append(saved)
            draftLabel = ""
            draftAPIKey = ""
            return saved
        } catch {
            errorMessage = error.localizedDescription
            return nil
        }
    }

    @discardableResult
    public func startSubscriptionLogin(accountID: String) async -> ProviderLoginSession? {
        guard !isReadOnly else { return nil }
        isMutating = true
        errorMessage = nil
        defer { isMutating = false }
        do {
            let session = try await service.startProviderLogin(accountID: accountID)
            activeLoginSession = session
            return session
        } catch {
            errorMessage = error.localizedDescription
            return nil
        }
    }

    /// Appends a live stream progress event to the active vendor login session (e.g. from `provider.login.event`).
    public func appendLoginStreamEvent(_ line: String, completed: Bool = false) {
        guard var session = activeLoginSession else { return }
        session.streamEvents.append(line)
        if completed {
            session.isCompleted = true
        }
        activeLoginSession = session
    }

    @discardableResult
    public func recordTermsCheck(
        accountID: String,
        vendor: String,
        plan: String,
        use: String,
        link: String
    ) async -> ProviderAccountItem? {
        guard !isReadOnly else { return nil }
        isMutating = true
        errorMessage = nil
        defer { isMutating = false }
        let formatter = DateFormatter()
        formatter.dateFormat = "yyyy-MM-dd"
        let today = formatter.string(from: Date())
        let item = ProviderTermsCheckItem(
            vendor: vendor,
            plan: plan,
            use: use,
            checkedOn: today,
            link: link,
            checkedByName: appStore.currentMember?.name ?? "Admin"
        )
        do {
            let updated = try await service.recordTermsCheck(accountID: accountID, terms: item)
            if let idx = accounts.firstIndex(where: { $0.id == updated.id }) {
                accounts[idx] = updated
            }
            termsTargetAccount = nil
            return updated
        } catch {
            errorMessage = error.localizedDescription
            return nil
        }
    }

    @discardableResult
    public func testAccount(accountID: String) async -> ProviderTestOutcome? {
        guard !isReadOnly else { return nil }
        isMutating = true
        errorMessage = nil
        defer { isMutating = false }
        do {
            let outcome = try await service.testProviderAccount(accountID: accountID)
            lastTestOutcomeByAccountID[accountID] = outcome
            if let refreshed = try? await service.listAccounts(organizationID: "") {
                self.accounts = refreshed
            }
            return outcome
        } catch {
            errorMessage = error.localizedDescription
            return nil
        }
    }

    @discardableResult
    public func saveBinding() async -> ModelBindingItem? {
        guard !isReadOnly else { return nil }
        let selectedAccount = bindingAccountID.isEmpty ? (accounts.first?.id ?? "") : bindingAccountID
        guard !selectedAccount.isEmpty else {
            errorMessage = "Select a provider account first."
            return nil
        }
        isMutating = true
        errorMessage = nil
        defer { isMutating = false }
        let draft = ModelBindingItem(
            id: "",
            scopeKind: bindingScopeKind,
            scopeID: bindingScopeID,
            role: bindingRole,
            backend: bindingBackend,
            model: bindingModel,
            effort: bindingEffort,
            accountIDs: [selectedAccount],
            version: 0
        )
        do {
            let saved = try await service.saveModelBinding(draft)
            if let idx = bindings.firstIndex(where: { $0.id == saved.id }) {
                bindings[idx] = saved
            } else {
                bindings.append(saved)
            }
            return saved
        } catch {
            errorMessage = error.localizedDescription
            return nil
        }
    }
}
