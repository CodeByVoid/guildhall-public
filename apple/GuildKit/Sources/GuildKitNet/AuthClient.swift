// GuildKitNet — PKCE S256, Keychain/in-memory token store, ASWebAuthenticationSession presenter,
// single-flight token refresh, and live-only EmergencyAction runner.
// Spec: Dev Plan §2.2, §2.7, §7.3, §9.13, §16.11; ADR 0040, ADR 0075.

import CryptoKit
import Foundation
import GuildKitCore
import Security

#if canImport(AuthenticationServices)
import AuthenticationServices
#endif

/// Stored authentication session for one Guild Hall hub.
public struct AuthTokens: Codable, Sendable, Equatable {
    public var hubBaseURL: String
    public var accessToken: String
    public var refreshToken: String
    public var deviceID: String
    public var memberID: String
    public var expiresAtMs: Int64

    public init(
        hubBaseURL: String,
        accessToken: String,
        refreshToken: String = "",
        deviceID: String,
        memberID: String = "",
        expiresAtMs: Int64 = 0
    ) {
        self.hubBaseURL = hubBaseURL
        self.accessToken = accessToken
        self.refreshToken = refreshToken
        self.deviceID = deviceID
        self.memberID = memberID
        self.expiresAtMs = expiresAtMs
    }
}

/// RFC 7636 PKCE S256 verifier/challenge pair.
public struct PKCEPair: Sendable, Equatable {
    public let verifier: String
    public let challenge: String
    public let method: String = "S256"

    public init(verifier: String) {
        self.verifier = verifier
        let digest = SHA256.hash(data: Data(verifier.utf8))
        self.challenge = Data(digest).base64URLEncodedString()
    }

    public static func generate(byteCount: Int = 32) -> PKCEPair {
        var bytes = [UInt8](repeating: 0, count: max(32, byteCount))
        var rng = SystemRandomNumberGenerator()
        for i in bytes.indices {
            bytes[i] = UInt8.random(in: 0...255, using: &rng)
        }
        return PKCEPair(verifier: Data(bytes).base64URLEncodedString())
    }
}

extension Data {
    /// RFC 4648 base64url encoding without `=` padding.
    public func base64URLEncodedString() -> String {
        base64EncodedString()
            .replacingOccurrences(of: "+", with: "-")
            .replacingOccurrences(of: "/", with: "_")
            .replacingOccurrences(of: "=", with: "")
    }
}

/// Persistence boundary for hub session tokens.
public protocol TokenStore: Sendable {
    func load(hubBaseURL: String) throws -> AuthTokens?
    func save(_ tokens: AuthTokens) throws
    func clear(hubBaseURL: String) throws
}

/// Thread-safe in-memory token store for tests and ephemeral spike sessions.
public final class InMemoryTokenStore: TokenStore, @unchecked Sendable {
    private let lock = NSLock()
    private var storage: [String: AuthTokens] = [:]

    public init(initial: AuthTokens? = nil) {
        if let initial {
            storage[initial.hubBaseURL] = initial
        }
    }

    public func load(hubBaseURL: String) throws -> AuthTokens? {
        lock.lock()
        defer { lock.unlock() }
        return storage[hubBaseURL]
    }

    public func save(_ tokens: AuthTokens) throws {
        lock.lock()
        storage[tokens.hubBaseURL] = tokens
        lock.unlock()
    }

    public func clear(hubBaseURL: String) throws {
        lock.lock()
        storage.removeValue(forKey: hubBaseURL)
        lock.unlock()
    }
}

/// Apple Keychain generic password token store (Dev Plan §7.3, §7.6).
public struct KeychainTokenStore: TokenStore, Sendable {
    public let service: String

    public init(service: String = "com.guildhall.auth.tokens") {
        self.service = service
    }

    public func load(hubBaseURL: String) throws -> AuthTokens? {
        let query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: hubBaseURL,
            kSecReturnData as String: true,
            kSecMatchLimit as String: kSecMatchLimitOne,
        ]
        var item: CFTypeRef?
        let status = SecItemCopyMatching(query as CFDictionary, &item)
        if status == errSecItemNotFound {
            return nil
        }
        guard status == errSecSuccess, let data = item as? Data else {
            throw GuildError(code: .internal, reason: .internalError, message: "Keychain read failed (OSStatus \(status))")
        }
        return try JSONDecoder().decode(AuthTokens.self, from: data)
    }

    public func save(_ tokens: AuthTokens) throws {
        let data = try JSONEncoder().encode(tokens)
        let query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: tokens.hubBaseURL,
        ]
        let attributes: [String: Any] = [
            kSecValueData as String: data,
            kSecAttrAccessible as String: kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly,
        ]
        let updateStatus = SecItemUpdate(query as CFDictionary, attributes as CFDictionary)
        if updateStatus == errSecItemNotFound {
            var addQuery = query
            addQuery.merge(attributes) { _, new in new }
            let addStatus = SecItemAdd(addQuery as CFDictionary, nil)
            guard addStatus == errSecSuccess else {
                throw GuildError(code: .internal, reason: .internalError, message: "Keychain save failed (OSStatus \(addStatus))")
            }
        } else if updateStatus != errSecSuccess {
            throw GuildError(code: .internal, reason: .internalError, message: "Keychain update failed (OSStatus \(updateStatus))")
        }
    }

    public func clear(hubBaseURL: String) throws {
        let query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: hubBaseURL,
        ]
        let status = SecItemDelete(query as CFDictionary)
        guard status == errSecSuccess || status == errSecItemNotFound else {
            throw GuildError(code: .internal, reason: .internalError, message: "Keychain delete failed (OSStatus \(status))")
        }
    }
}

/// Abstraction over `ASWebAuthenticationSession` so Feishu OAuth PKCE flows are testable.
public protocol WebAuthSessionPresenter: Sendable {
    @MainActor
    func authenticate(url: URL, callbackURLScheme: String) async throws -> URL
}

#if canImport(AuthenticationServices) && (os(macOS) || os(iOS))
/// Production `ASWebAuthenticationSession` presenter for `guildhall://auth` callbacks.
@MainActor
public final class ASWebAuthenticationSessionPresenter: NSObject, WebAuthSessionPresenter, ASWebAuthenticationPresentationContextProviding {
    private var activeSession: ASWebAuthenticationSession?

    public override init() {
        super.init()
    }

    public func authenticate(url: URL, callbackURLScheme: String) async throws -> URL {
        try await withCheckedThrowingContinuation { continuation in
            let session = ASWebAuthenticationSession(url: url, callbackURLScheme: callbackURLScheme) { [weak self] callbackURL, error in
                Task { @MainActor in
                    self?.activeSession = nil
                }
                if let error {
                    continuation.resume(throwing: error)
                } else if let callbackURL {
                    continuation.resume(returning: callbackURL)
                } else {
                    continuation.resume(throwing: GuildError(
                        code: .canceled,
                        reason: .unknown("auth_canceled"),
                        message: "Sign-in was cancelled"
                    ))
                }
            }
            session.presentationContextProvider = self
            session.prefersEphemeralWebBrowserSession = false
            self.activeSession = session
            if !session.start() {
                self.activeSession = nil
                continuation.resume(throwing: GuildError(
                    code: .internal,
                    reason: .internalError,
                    message: "Unable to start ASWebAuthenticationSession"
                ))
            }
        }
    }

    public func presentationAnchor(for session: ASWebAuthenticationSession) -> ASPresentationAnchor {
        #if os(macOS)
        return NSApplication.shared.keyWindow ?? NSApplication.shared.windows.first ?? ASPresentationAnchor()
        #else
        return ASPresentationAnchor()
        #endif
    }
}
#endif

/// Manages Feishu OAuth PKCE sign-in, fakehub dev-token sign-in, and single-flight token refresh.
public actor AuthClient {
    public typealias RefreshHandler = @Sendable (_ refreshToken: String, _ deviceID: String) async throws -> AuthTokens
    public typealias RevokedHandler = @Sendable () async -> Void

    private let hubBaseURL: String
    private let tokenStore: any TokenStore
    private let presenter: (any WebAuthSessionPresenter)?
    private var currentTokens: AuthTokens?
    private var inFlightRefresh: Task<AuthTokens, Error>?
    private var onDeviceRevoked: RevokedHandler?

    public init(
        hubBaseURL: String,
        tokenStore: any TokenStore = InMemoryTokenStore(),
        presenter: (any WebAuthSessionPresenter)? = nil,
        onDeviceRevoked: RevokedHandler? = nil
    ) {
        self.hubBaseURL = hubBaseURL
        self.tokenStore = tokenStore
        self.presenter = presenter
        self.onDeviceRevoked = onDeviceRevoked
        self.currentTokens = try? tokenStore.load(hubBaseURL: hubBaseURL)
    }

    public func tokens() -> AuthTokens? {
        currentTokens
    }

    public func accessToken() -> String? {
        currentTokens?.accessToken
    }

    public func deviceID() -> String {
        if let existing = currentTokens?.deviceID, !existing.isEmpty {
            return existing
        }
        return GuildULID.generate(prefix: "dev_")
    }

    public func setTokens(_ tokens: AuthTokens) throws {
        currentTokens = tokens
        try tokenStore.save(tokens)
    }

    public func signOut() throws {
        currentTokens = nil
        inFlightRefresh?.cancel()
        inFlightRefresh = nil
        try tokenStore.clear(hubBaseURL: hubBaseURL)
    }

    /// Executes Feishu OAuth PKCE S256 sign-in via `AuthService.StartFeishuLogin` + `CompleteLogin` (Dev Plan §2.2).
    public func signInWithFeishu(
        rpc: RPCClient,
        deviceInfo: Guildhall_V1_DeviceInfo,
        callbackScheme: String = "guildhall"
    ) async throws -> (tokens: AuthTokens, memberID: String, privacy: Guildhall_V1_PrivacyState?) {
        guard let presenter else {
            throw GuildError(code: .failedPrecondition, reason: .unknown("no_web_auth_presenter"), message: "No WebAuthSessionPresenter configured")
        }
        let pkce = PKCEPair.generate()
        var startReq = Guildhall_V1_StartFeishuLoginRequest()
        startReq.platform = deviceInfo.clientKind == .unspecified ? .macos : deviceInfo.clientKind
        startReq.redirectKind = .appScheme
        startReq.deviceID = deviceInfo.deviceID

        let startResp = try await rpc.startFeishuLogin(startReq)
        guard var authComps = URLComponents(string: startResp.authorizeURL) else {
            throw GuildError(code: .invalidArgument, reason: .urlInvalid, message: "Invalid Feishu authorize URL")
        }
        // Attach client PKCE S256 challenge if not already embedded by server.
        var queryItemsToSend = authComps.queryItems ?? []
        if !queryItemsToSend.contains(where: { $0.name == "code_challenge" }) {
            queryItemsToSend.append(URLQueryItem(name: "code_challenge", value: pkce.challenge))
            queryItemsToSend.append(URLQueryItem(name: "code_challenge_method", value: pkce.method))
            authComps.queryItems = queryItemsToSend
        }
        guard let authURL = authComps.url else {
            throw GuildError(code: .invalidArgument, reason: .urlInvalid, message: "Invalid Feishu authorize URL")
        }

        let callbackURL = try await presenter.authenticate(url: authURL, callbackURLScheme: callbackScheme)
        let components = URLComponents(url: callbackURL, resolvingAgainstBaseURL: false)
        let queryItems = components?.queryItems ?? []
        guard let oneTimeCode = queryItems.first(where: { $0.name == "code" })?.value, !oneTimeCode.isEmpty else {
            throw GuildError(code: .unauthenticated, reason: .unknown("missing_auth_code"), message: "Callback missing code parameter")
        }
        if let returnedState = queryItems.first(where: { $0.name == "state" })?.value,
           !startResp.state.isEmpty,
           returnedState != startResp.state
        {
            throw GuildError(code: .unauthenticated, reason: .unknown("state_mismatch"), message: "OAuth state mismatch")
        }

        var completeReq = Guildhall_V1_CompleteLoginRequest()
        completeReq.oneTimeCode = oneTimeCode
        completeReq.codeVerifier = pkce.verifier
        completeReq.deviceInfo = deviceInfo

        let completeResp = try await rpc.completeLogin(completeReq)
        let newTokens = AuthTokens(
            hubBaseURL: hubBaseURL,
            accessToken: completeResp.accessToken,
            refreshToken: completeResp.refreshToken,
            deviceID: completeResp.deviceID.isEmpty ? deviceInfo.deviceID : completeResp.deviceID,
            memberID: completeResp.memberID,
            expiresAtMs: completeResp.accessExpiresAt
        )
        try setTokens(newTokens)
        return (newTokens, completeResp.memberID, completeResp.hasPrivacy ? completeResp.privacy : nil)
    }

    /// Signs in directly with a fakehub dev token and verifies it against `MeService.GetMe`.
    public func signInWithDevToken(
        accessToken: String,
        deviceID: String,
        rpc: RPCClient
    ) async throws -> Guildhall_V1_GetMeResponse {
        let candidate = AuthTokens(
            hubBaseURL: hubBaseURL,
            accessToken: accessToken,
            refreshToken: "",
            deviceID: deviceID
        )
        try setTokens(candidate)
        do {
            let me = try await rpc.getMe()
            var updated = candidate
            if me.hasMember {
                updated.memberID = me.member.id
            }
            try setTokens(updated)
            return me
        } catch {
            try? signOut()
            throw error
        }
    }

    /// Single-flight refresh token rotation: coalesces concurrent callers so a refresh token
    /// is never sent twice (preventing ADR 0040 reuse revocation).
    public func refreshSingleFlight(using refreshHandler: @escaping RefreshHandler) async throws -> AuthTokens {
        if let existing = inFlightRefresh {
            return try await existing.value
        }
        guard let current = currentTokens, !current.refreshToken.isEmpty else {
            throw GuildError(code: .unauthenticated, reason: .tokenExpired, message: "No refresh token available")
        }
        let refreshToken = current.refreshToken
        let devID = current.deviceID
        let task = Task<AuthTokens, Error> {
            try await refreshHandler(refreshToken, devID)
        }
        inFlightRefresh = task
        defer { inFlightRefresh = nil }

        do {
            let rotated = try await task.value
            try setTokens(rotated)
            return rotated
        } catch let err as GuildError where err.reason == .deviceRevoked {
            try? signOut()
            await onDeviceRevoked?()
            throw err
        } catch {
            throw error
        }
    }
}

/// Live-only emergency admin action helper (Dev Plan §2.7, §9.13, §16.11, ADR 0075).
/// Never enqueues into the offline outbox.
public enum EmergencyActionHelper {
    /// Canonical signing payload per ADR 0075: `<procedure>|<idempotency_key>|<unix_ms>`.
    public static func signingPayload(procedure: String, idempotencyKey: String, unixMs: Int64) -> Data {
        Data("\(procedure)|\(idempotencyKey)|\(unixMs)".utf8)
    }

    /// Signs an emergency-action re-authentication proof using P-256 ECDSA (DER representation).
    public static func makeReauthProof(
        procedure: String,
        idempotencyKey: String,
        unixMs: Int64,
        privateKey: P256.Signing.PrivateKey
    ) throws -> Guildhall_V1_Reauth {
        let payload = signingPayload(procedure: procedure, idempotencyKey: idempotencyKey, unixMs: unixMs)
        let signature = try privateKey.signature(for: payload)
        var reauth = Guildhall_V1_Reauth()
        reauth.unixMs = unixMs
        reauth.signature = signature.derRepresentation
        return reauth
    }

    /// Executes a live-only emergency action; fails immediately if the hub is not reachable.
    public static func executeLive<T: Sendable>(
        isHubReachable: Bool,
        action: @Sendable () async throws -> T
    ) async throws -> T {
        guard isHubReachable else {
            throw GuildError(
                code: .unavailable,
                reason: .backendDown,
                message: "Not sent: the hub is not reachable"
            )
        }
        return try await action()
    }
}
