// GuildHallMacCore — Service protocol, DTOs, live Connect RPC adapter, and stateful fake for
// P19 › Providers and models (WP-145: API Key & Subscription accounts, vendor login stream,
// Q22 Terms Check, Test connection, and Model bindings).

import Foundation
import GuildKitCore
import GuildKitNet
import GuildKitState

public struct ProviderTermsCheckItem: Sendable, Equatable, Hashable {
    public let vendor: String
    public let plan: String
    public let use: String
    public let checkedOn: String
    public let link: String
    public let checkedByName: String

    public init(
        vendor: String,
        plan: String,
        use: String,
        checkedOn: String,
        link: String,
        checkedByName: String = ""
    ) {
        self.vendor = vendor
        self.plan = plan
        self.use = use
        self.checkedOn = checkedOn
        self.link = link
        self.checkedByName = checkedByName
    }

    public static func from(_ t: Guildhall_V1_TermsCheck) -> ProviderTermsCheckItem {
        ProviderTermsCheckItem(
            vendor: t.vendor,
            plan: t.plan,
            use: t.use,
            checkedOn: t.checkedOn,
            link: t.link,
            checkedByName: t.hasCheckedBy ? t.checkedBy.name : ""
        )
    }
}

public struct ProviderAccountItem: Sendable, Equatable, Identifiable {
    public let id: String
    public let organizationID: String
    public let vendor: String
    public let mode: Guildhall_V1_ProviderMode
    public let label: String
    public let secretSet: Bool
    public let termsCheck: ProviderTermsCheckItem?
    public let enabled: Bool
    public let status: String
    public let lastTestSummary: String?
    public let lastTestPassed: Bool?
    public let version: Int64

    public init(
        id: String,
        organizationID: String,
        vendor: String,
        mode: Guildhall_V1_ProviderMode,
        label: String,
        secretSet: Bool,
        termsCheck: ProviderTermsCheckItem? = nil,
        enabled: Bool = true,
        status: String = "untested",
        lastTestSummary: String? = nil,
        lastTestPassed: Bool? = nil,
        version: Int64 = 1
    ) {
        self.id = id
        self.organizationID = organizationID
        self.vendor = vendor
        self.mode = mode
        self.label = label
        self.secretSet = secretSet
        self.termsCheck = termsCheck
        self.enabled = enabled
        self.status = status
        self.lastTestSummary = lastTestSummary
        self.lastTestPassed = lastTestPassed
        self.version = version
    }

    public static func from(_ a: Guildhall_V1_ProviderAccount) -> ProviderAccountItem {
        ProviderAccountItem(
            id: a.id,
            organizationID: a.organizationID,
            vendor: a.vendor,
            mode: a.mode,
            label: a.label,
            secretSet: a.secretSet,
            termsCheck: a.hasTermsCheck ? .from(a.termsCheck) : nil,
            enabled: a.enabled,
            status: a.status,
            lastTestSummary: a.hasLastTest ? a.lastTest.summary : nil,
            lastTestPassed: a.hasLastTest ? (a.lastTest.state == .passed) : nil,
            version: a.version
        )
    }
}

public struct ProviderLoginSession: Sendable, Equatable, Identifiable {
    public var id: String { "\(accountID)-\(userCode)" }
    public let accountID: String
    public let loginURL: String
    public let userCode: String
    public let expiresAtMs: Int64
    public var streamEvents: [String]
    public var isCompleted: Bool

    public init(
        accountID: String,
        loginURL: String,
        userCode: String,
        expiresAtMs: Int64,
        streamEvents: [String] = [],
        isCompleted: Bool = false
    ) {
        self.accountID = accountID
        self.loginURL = loginURL
        self.userCode = userCode
        self.expiresAtMs = expiresAtMs
        self.streamEvents = streamEvents
        self.isCompleted = isCompleted
    }
}

public struct ModelBindingItem: Sendable, Equatable, Identifiable {
    public let id: String
    public let scopeKind: String
    public let scopeID: String
    public let role: String
    public let backend: String
    public let model: String
    public let effort: String
    public let accountIDs: [String]
    public let version: Int64

    public init(
        id: String,
        scopeKind: String,
        scopeID: String,
        role: String,
        backend: String,
        model: String,
        effort: String = "medium",
        accountIDs: [String],
        version: Int64 = 1
    ) {
        self.id = id
        self.scopeKind = scopeKind
        self.scopeID = scopeID
        self.role = role
        self.backend = backend
        self.model = model
        self.effort = effort
        self.accountIDs = accountIDs
        self.version = version
    }

    public static func from(_ b: Guildhall_V1_ModelBinding) -> ModelBindingItem {
        ModelBindingItem(
            id: b.id,
            scopeKind: b.scopeKind,
            scopeID: b.scopeID,
            role: b.role,
            backend: b.backend,
            model: b.model,
            effort: b.effort,
            accountIDs: b.accountIds,
            version: b.version
        )
    }
}

public struct ProviderTestOutcome: Sendable, Equatable {
    public let passed: Bool
    public let summary: String
    public let checks: [(key: String, passed: Bool, detail: String)]

    public static func == (lhs: ProviderTestOutcome, rhs: ProviderTestOutcome) -> Bool {
        lhs.passed == rhs.passed && lhs.summary == rhs.summary && lhs.checks.count == rhs.checks.count
    }

    public init(passed: Bool, summary: String, checks: [(key: String, passed: Bool, detail: String)] = []) {
        self.passed = passed
        self.summary = summary
        self.checks = checks
    }
}

public protocol ProvidersServiceClient: Sendable {
    func listAccounts(organizationID: String) async throws -> [ProviderAccountItem]
    func saveAccount(
        id: String?,
        organizationID: String,
        vendor: String,
        mode: Guildhall_V1_ProviderMode,
        label: String,
        apiKey: String?,
        enabled: Bool,
        expectedVersion: Int64
    ) async throws -> ProviderAccountItem
    func startProviderLogin(accountID: String) async throws -> ProviderLoginSession
    func recordTermsCheck(accountID: String, terms: ProviderTermsCheckItem) async throws -> ProviderAccountItem
    func testProviderAccount(accountID: String) async throws -> ProviderTestOutcome
    func listModelBindings(scopeKind: String, scopeID: String) async throws -> [ModelBindingItem]
    func saveModelBinding(_ binding: ModelBindingItem) async throws -> ModelBindingItem
}

public final class RPCProvidersServiceClient: ProvidersServiceClient, Sendable {
    private let rpc: RPCClient

    public init(rpc: RPCClient) {
        self.rpc = rpc
    }

    public func listAccounts(organizationID: String) async throws -> [ProviderAccountItem] {
        let resp = try await rpc.listProviderAccounts(organizationID: organizationID)
        return resp.accounts.map(ProviderAccountItem.from)
    }

    public func saveAccount(
        id: String?,
        organizationID: String,
        vendor: String,
        mode: Guildhall_V1_ProviderMode,
        label: String,
        apiKey: String?,
        enabled: Bool,
        expectedVersion: Int64
    ) async throws -> ProviderAccountItem {
        var req = Guildhall_V1_SaveProviderAccountRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        if let id, !id.isEmpty { req.id = id }
        req.organizationID = organizationID
        req.vendor = vendor
        req.mode = mode
        req.label = label
        if let apiKey, !apiKey.isEmpty { req.apiKey = apiKey }
        req.enabled = enabled
        req.expectedVersion = expectedVersion
        let resp = try await rpc.saveProviderAccount(req)
        return .from(resp.account)
    }

    public func startProviderLogin(accountID: String) async throws -> ProviderLoginSession {
        let resp = try await rpc.startProviderLogin(accountID: accountID)
        return ProviderLoginSession(
            accountID: accountID,
            loginURL: resp.loginURL,
            userCode: resp.userCode,
            expiresAtMs: resp.expiresAt,
            streamEvents: ["Login initiated on hub — waiting for vendor authorization"]
        )
    }

    public func recordTermsCheck(accountID: String, terms: ProviderTermsCheckItem) async throws -> ProviderAccountItem {
        var tc = Guildhall_V1_TermsCheck()
        tc.vendor = terms.vendor
        tc.plan = terms.plan
        tc.use = terms.use
        tc.checkedOn = terms.checkedOn
        tc.link = terms.link
        var req = Guildhall_V1_RecordTermsCheckRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.accountID = accountID
        req.termsCheck = tc
        let resp = try await rpc.recordTermsCheck(req)
        return .from(resp.account)
    }

    public func testProviderAccount(accountID: String) async throws -> ProviderTestOutcome {
        let resp = try await rpc.testProviderAccount(accountID: accountID)
        let checks = resp.result.checks.map { ($0.key, $0.state == .pass, $0.errorText) }
        return ProviderTestOutcome(
            passed: resp.result.state == .passed,
            summary: resp.result.summary,
            checks: checks
        )
    }

    public func listModelBindings(scopeKind: String, scopeID: String) async throws -> [ModelBindingItem] {
        let resp = try await rpc.listModelBindings(scopeKind: scopeKind, scopeID: scopeID)
        return resp.bindings.map(ModelBindingItem.from)
    }

    public func saveModelBinding(_ binding: ModelBindingItem) async throws -> ModelBindingItem {
        var proto = Guildhall_V1_ModelBinding()
        proto.id = binding.id
        proto.scopeKind = binding.scopeKind
        proto.scopeID = binding.scopeID
        proto.role = binding.role
        proto.backend = binding.backend
        proto.model = binding.model
        proto.effort = binding.effort
        proto.accountIds = binding.accountIDs
        proto.version = binding.version
        var req = Guildhall_V1_SaveModelBindingRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.binding = proto
        req.expectedVersion = binding.version
        let resp = try await rpc.saveModelBinding(req)
        return .from(resp.binding)
    }
}

public actor FakeProvidersServiceClient: ProvidersServiceClient {
    public private(set) var accounts: [ProviderAccountItem]
    public private(set) var bindings: [ModelBindingItem]
    public private(set) var storedSecretRefs: [String: String] = [:]
    public private(set) var loginSessions: [String: ProviderLoginSession] = [:]
    public private(set) var auditedActions: [String] = []
    public var shouldFailLoad: Bool = false

    public init(
        accounts: [ProviderAccountItem]? = nil,
        bindings: [ModelBindingItem]? = nil
    ) {
        self.accounts = accounts ?? [
            ProviderAccountItem(
                id: "prv_anthropic_api",
                organizationID: "org_default",
                vendor: "anthropic",
                mode: .apiKey,
                label: "Anthropic Team API",
                secretSet: true,
                termsCheck: ProviderTermsCheckItem(
                    vendor: "anthropic",
                    plan: "Commercial API",
                    use: "Team coding & coordination",
                    checkedOn: "2026-12-01",
                    link: "https://www.anthropic.com/legal/commercial-terms",
                    checkedByName: "Lin"
                ),
                enabled: true,
                status: "ok",
                lastTestSummary: "API reachable (142 ms)",
                lastTestPassed: true,
                version: 1
            ),
            ProviderAccountItem(
                id: "prv_openai_sub",
                organizationID: "org_default",
                vendor: "openai",
                mode: .subscription,
                label: "OpenAI Codex Team",
                secretSet: false,
                termsCheck: nil,
                enabled: true,
                status: "untested",
                version: 1
            ),
        ]
        self.bindings = bindings ?? [
            ModelBindingItem(
                id: "bnd_coord_1",
                scopeKind: "project",
                scopeID: "prj_core",
                role: "coordinator",
                backend: "hermes",
                model: "claude-sonnet-4-5",
                effort: "medium",
                accountIDs: ["prv_anthropic_api"],
                version: 1
            ),
        ]
    }

    public func listAccounts(organizationID: String) async throws -> [ProviderAccountItem] {
        _ = organizationID
        if shouldFailLoad {
            throw GuildError(code: .unavailable, reason: .backendDown, message: "Providers unavailable")
        }
        return accounts
    }

    public func saveAccount(
        id: String?,
        organizationID: String,
        vendor: String,
        mode: Guildhall_V1_ProviderMode,
        label: String,
        apiKey: String?,
        enabled: Bool,
        expectedVersion: Int64
    ) async throws -> ProviderAccountItem {
        let resolvedID = (id?.isEmpty == false) ? id! : "prv_\(UUID().uuidString.prefix(8).lowercased())"
        let hadSecret = accounts.first(where: { $0.id == resolvedID })?.secretSet ?? false
        let secretSet = hadSecret || (apiKey?.isEmpty == false)
        if let apiKey, !apiKey.isEmpty {
            // Never return raw secret; track only secret_ref internally!
            storedSecretRefs[resolvedID] = "sec_ref_\(resolvedID)"
        }
        let existingTerms = accounts.first(where: { $0.id == resolvedID })?.termsCheck
        let item = ProviderAccountItem(
            id: resolvedID,
            organizationID: organizationID.isEmpty ? "org_default" : organizationID,
            vendor: vendor,
            mode: mode,
            label: label,
            secretSet: secretSet,
            termsCheck: existingTerms,
            enabled: enabled,
            status: secretSet ? "untested" : "login_required",
            version: expectedVersion + 1
        )
        if let idx = accounts.firstIndex(where: { $0.id == resolvedID }) {
            accounts[idx] = item
        } else {
            accounts.append(item)
        }
        auditedActions.append("provider.saved:\(resolvedID)")
        return item
    }

    public func startProviderLogin(accountID: String) async throws -> ProviderLoginSession {
        guard let idx = accounts.firstIndex(where: { $0.id == accountID }) else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "Account not found")
        }
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        let session = ProviderLoginSession(
            accountID: accountID,
            loginURL: "https://auth.\(accounts[idx].vendor).example/device",
            userCode: "GH-\(Int.random(in: 1000...9999))",
            expiresAtMs: nowMs + 600_000,
            streamEvents: [
                "Hub started vendor device-code session for \(accounts[idx].label)",
                "Awaiting browser verification on \(accounts[idx].vendor)",
            ],
            isCompleted: false
        )
        loginSessions[accountID] = session
        auditedActions.append("provider.login_started:\(accountID)")
        return session
    }

    public func completeFakeLogin(accountID: String) {
        if var session = loginSessions[accountID] {
            session.streamEvents.append("Vendor login succeeded; credentials encrypted on hub")
            session.isCompleted = true
            loginSessions[accountID] = session
        }
        if let idx = accounts.firstIndex(where: { $0.id == accountID }) {
            let old = accounts[idx]
            accounts[idx] = ProviderAccountItem(
                id: old.id,
                organizationID: old.organizationID,
                vendor: old.vendor,
                mode: old.mode,
                label: old.label,
                secretSet: true,
                termsCheck: old.termsCheck,
                enabled: old.enabled,
                status: "ok",
                lastTestSummary: "Subscription active",
                lastTestPassed: true,
                version: old.version + 1
            )
        }
    }

    public func recordTermsCheck(accountID: String, terms: ProviderTermsCheckItem) async throws -> ProviderAccountItem {
        guard let idx = accounts.firstIndex(where: { $0.id == accountID }) else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "Account not found")
        }
        let old = accounts[idx]
        let updated = ProviderAccountItem(
            id: old.id,
            organizationID: old.organizationID,
            vendor: old.vendor,
            mode: old.mode,
            label: old.label,
            secretSet: old.secretSet,
            termsCheck: terms,
            enabled: old.enabled,
            status: old.status,
            lastTestSummary: old.lastTestSummary,
            lastTestPassed: old.lastTestPassed,
            version: old.version + 1
        )
        accounts[idx] = updated
        auditedActions.append("provider.terms_checked:\(accountID)")
        return updated
    }

    public func testProviderAccount(accountID: String) async throws -> ProviderTestOutcome {
        guard let idx = accounts.firstIndex(where: { $0.id == accountID }) else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "Account not found")
        }
        let old = accounts[idx]
        let passed = old.secretSet || old.mode == .subscription
        let summary = passed ? "Connected to \(old.vendor) (98 ms)" : "Missing API key"
        accounts[idx] = ProviderAccountItem(
            id: old.id,
            organizationID: old.organizationID,
            vendor: old.vendor,
            mode: old.mode,
            label: old.label,
            secretSet: old.secretSet,
            termsCheck: old.termsCheck,
            enabled: old.enabled,
            status: passed ? "ok" : "failing",
            lastTestSummary: summary,
            lastTestPassed: passed,
            version: old.version
        )
        auditedActions.append("provider.tested:\(accountID):\(passed)")
        return ProviderTestOutcome(passed: passed, summary: summary, checks: [("auth", passed, summary)])
    }

    public func listModelBindings(scopeKind: String, scopeID: String) async throws -> [ModelBindingItem] {
        if shouldFailLoad {
            throw GuildError(code: .unavailable, reason: .backendDown, message: "Bindings unavailable")
        }
        return bindings.filter { b in
            (scopeKind.isEmpty || b.scopeKind == scopeKind) && (scopeID.isEmpty || b.scopeID == scopeID)
        }
    }

    public func saveModelBinding(_ binding: ModelBindingItem) async throws -> ModelBindingItem {
        // Enforce Q22 contract: subscription account on a project requires a recorded terms check!
        if binding.scopeKind == "project" {
            for accID in binding.accountIDs {
                if let acc = accounts.first(where: { $0.id == accID }),
                   acc.mode == .subscription,
                   acc.termsCheck == nil
                {
                    throw GuildError(
                        code: .failedPrecondition,
                        reason: .termsCheckMissing,
                        message: "Record vendor terms check (Q22) before binding a subscription account to a shared project."
                    )
                }
            }
        }
        let resolvedID = binding.id.isEmpty ? "bnd_\(UUID().uuidString.prefix(8).lowercased())" : binding.id
        let saved = ModelBindingItem(
            id: resolvedID,
            scopeKind: binding.scopeKind,
            scopeID: binding.scopeID,
            role: binding.role,
            backend: binding.backend,
            model: binding.model,
            effort: binding.effort,
            accountIDs: binding.accountIDs,
            version: binding.version + 1
        )
        if let idx = bindings.firstIndex(where: { $0.id == resolvedID }) {
            bindings[idx] = saved
        } else {
            bindings.append(saved)
        }
        auditedActions.append("model_binding.saved:\(resolvedID)")
        return saved
    }
}
