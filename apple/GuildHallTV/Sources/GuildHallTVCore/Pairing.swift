// GuildHallTVCore — TV Wall Pairing, 6-character code generator, Keychain credential storage,
// cached snapshot persistence, and instant Revoked screen handling.
// Spec: Dev Plan §12.5, §12.6, §12.13, WP-310; Master Plan C33, R51; ADR 0455.

import Foundation
import GuildKitCore
import GuildKitData
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Observation
import Security

/// Persisted paired TV wall device credential (stored in tvOS Keychain, never logged).
public struct WallCredential: Codable, Sendable, Equatable {
    public var wallID: String
    public var wallToken: String
    public var hubBaseURL: String
    public var name: String
    public var scope: String
    public var mode: WallEffectiveMode
    public var ambientStart: String?
    public var language: GuildLocale

    public init(
        wallID: String,
        wallToken: String,
        hubBaseURL: String,
        name: String = "Team room TV",
        scope: String = "all",
        mode: WallEffectiveMode = .full,
        ambientStart: String? = WallConstants.defaultAmbientStart,
        language: GuildLocale = .en
    ) {
        self.wallID = wallID
        self.wallToken = wallToken
        self.hubBaseURL = hubBaseURL
        self.name = name
        self.scope = scope
        self.mode = mode
        self.ambientStart = ambientStart
        self.language = language
    }
}

/// Unambiguous 6-character pairing code utilities matching `backend/internal/wall` (Crockford 32-char alphabet).
public enum WallPairingCode {
    /// Generates a random 6-character pairing code from `WallConstants.pairingAlphabet`.
    public static func generate(randomBytes: (Int) -> [UInt8] = defaultRandomBytes) -> String {
        let alphabet = WallConstants.pairingAlphabet
        let bytes = randomBytes(WallConstants.pairingCodeLength)
        var chars: [Character] = []
        chars.reserveCapacity(WallConstants.pairingCodeLength)
        for i in 0..<WallConstants.pairingCodeLength {
            let b = i < bytes.count ? Int(bytes[i]) : i
            chars.append(alphabet[b % alphabet.count])
        }
        return String(chars)
    }

    /// Normalizes user-entered pairing codes (strips whitespace/dashes, uppercases).
    public static func normalize(_ raw: String) -> String {
        raw.trimmingCharacters(in: .whitespacesAndNewlines)
            .replacingOccurrences(of: "-", with: "")
            .replacingOccurrences(of: " ", with: "")
            .uppercased()
    }

    /// Validates that `raw` normalizes to exactly 6 characters in the Crockford pairing alphabet.
    public static func isValid(_ raw: String) -> Bool {
        let code = normalize(raw)
        guard code.count == WallConstants.pairingCodeLength else { return false }
        let allowed = Set(WallConstants.pairingAlphabet)
        return code.allSatisfy { allowed.contains($0) }
    }

    public static func defaultRandomBytes(_ count: Int) -> [UInt8] {
        var bytes = [UInt8](repeating: 0, count: count)
        var rng = SystemRandomNumberGenerator()
        for i in 0..<count {
            bytes[i] = UInt8.random(in: 0...255, using: &rng)
        }
        return bytes
    }
}

// MARK: - Secure Wall Credential Persistence

/// Persistence boundary for the paired tvOS wall token.
public protocol WallCredentialStore: Sendable {
    func load() throws -> WallCredential?
    func save(_ credential: WallCredential) throws
    func clear() throws
}

/// Thread-safe in-memory credential store for automated macOS/tvOS unit & acceptance tests.
public final class InMemoryWallCredentialStore: WallCredentialStore, @unchecked Sendable {
    private let lock = NSLock()
    private var stored: WallCredential?

    public init(initial: WallCredential? = nil) {
        self.stored = initial
    }

    public func load() throws -> WallCredential? {
        lock.lock()
        defer { lock.unlock() }
        return stored
    }

    public func save(_ credential: WallCredential) throws {
        lock.lock()
        stored = credential
        lock.unlock()
    }

    public func clear() throws {
        lock.lock()
        stored = nil
        lock.unlock()
    }
}

/// Production Apple Keychain wall token store (`com.<team>.guildhall.wall`, Master Plan C33).
public struct KeychainWallCredentialStore: WallCredentialStore, Sendable {
    public let service: String
    public let account: String

    public init(
        service: String = "com.guildhall.app.tv.wall",
        account: String = "guildhall.wall.device.token"
    ) {
        self.service = service
        self.account = account
    }

    public func load() throws -> WallCredential? {
        let query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: account,
            kSecReturnData as String: true,
            kSecMatchLimit as String: kSecMatchLimitOne,
        ]
        var item: CFTypeRef?
        let status = SecItemCopyMatching(query as CFDictionary, &item)
        if status == errSecItemNotFound {
            return nil
        }
        guard status == errSecSuccess, let data = item as? Data else {
            throw GuildError(code: .internal, reason: .internalError, message: "Wall Keychain read failed (OSStatus \(status))")
        }
        return try JSONDecoder().decode(WallCredential.self, from: data)
    }

    public func save(_ credential: WallCredential) throws {
        let data = try JSONEncoder().encode(credential)
        let query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: account,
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
                throw GuildError(code: .internal, reason: .internalError, message: "Wall Keychain save failed (OSStatus \(addStatus))")
            }
        } else if updateStatus != errSecSuccess {
            throw GuildError(code: .internal, reason: .internalError, message: "Wall Keychain update failed (OSStatus \(updateStatus))")
        }
    }

    public func clear() throws {
        let query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: account,
        ]
        let status = SecItemDelete(query as CFDictionary)
        guard status == errSecSuccess || status == errSecItemNotFound else {
            throw GuildError(code: .internal, reason: .internalError, message: "Wall Keychain delete failed (OSStatus \(status))")
        }
    }
}

// MARK: - Snapshot Cache (for < 2.0 s instant launch, deleted immediately on revoke)

/// Persistence boundary for the last `WallState` snapshot (Master Plan C33).
public protocol WallSnapshotCache: Sendable {
    func load() -> WallState?
    func save(_ state: WallState)
    func clear()
}

/// In-memory snapshot cache for deterministic unit and soak tests.
public final class InMemoryWallSnapshotCache: WallSnapshotCache, @unchecked Sendable {
    private let lock = NSLock()
    private var cached: WallState?

    public init(initial: WallState? = nil) {
        self.cached = initial
    }

    public func load() -> WallState? {
        lock.lock()
        defer { lock.unlock() }
        return cached
    }

    public func save(_ state: WallState) {
        lock.lock()
        cached = state
        lock.unlock()
    }

    public func clear() {
        lock.lock()
        cached = nil
        lock.unlock()
    }
}

/// GRDB-backed snapshot cache persisting the latest `wall` topic snapshot in `GuildCacheDatabase`.
public final class GRDBWallSnapshotCache: WallSnapshotCache, Sendable {
    private static let kvKey = "wall.latest_snapshot"

    private struct Envelope: Codable, Sendable {
        let lastSeq: Int64
        let mode: String
        let scope: String
        let threads: [WallThreadState]
        let queue: WallQueueState?
        let projects: [WallProjectState]
        let generatedAt: Int64
        let language: String
    }

    private let database: GuildCacheDatabase

    public init(database: GuildCacheDatabase) {
        self.database = database
    }

    public func load() -> WallState? {
        guard let env = try? database.loadCodable(Envelope.self, forKey: Self.kvKey) else { return nil }
        var state = WallState()
        state.base.hasSnapshot = true
        state.base.lastSeq = env.lastSeq
        state.base.lastOutcome = .snapshot
        state.mode = env.mode
        state.scope = env.scope
        state.threads = env.threads
        state.queue = env.queue
        state.projects = env.projects
        state.generatedAt = env.generatedAt
        state.language = env.language
        return state
    }

    public func save(_ state: WallState) {
        let env = Envelope(
            lastSeq: state.base.lastSeq,
            mode: state.mode,
            scope: state.scope,
            threads: state.threads,
            queue: state.queue,
            projects: state.projects,
            generatedAt: state.generatedAt,
            language: state.language
        )
        try? database.saveCodable(env, forKey: Self.kvKey, updatedAt: state.generatedAt)
    }

    public func clear() {
        try? database.deleteKV(key: Self.kvKey)
    }
}

// MARK: - Hub Pairing & Snapshot RPC Transport

public struct PairWallSubmission: Sendable, Equatable {
    public var pairingCode: String
    public var name: String
    public var scope: String
    public var mode: WallEffectiveMode
    public var ambientStart: String?
    public var language: GuildLocale
    public var appVersion: String

    public init(
        pairingCode: String,
        name: String = "Team room TV",
        scope: String = "all",
        mode: WallEffectiveMode = .full,
        ambientStart: String? = WallConstants.defaultAmbientStart,
        language: GuildLocale = .en,
        appVersion: String = "1.0.0-tvos"
    ) {
        self.pairingCode = pairingCode
        self.name = name
        self.scope = scope
        self.mode = mode
        self.ambientStart = ambientStart
        self.language = language
        self.appVersion = appVersion
    }
}

public protocol WallRPCTransport: Sendable {
    func pairWall(_ submission: PairWallSubmission) async throws -> Guildhall_V1_PairWallResponse
    func getWallSnapshot(wallToken: String) async throws -> Guildhall_V1_WallSnapshot?
}

/// Production Connect RPC transport backed by `GuildKitNet.RPCClient`.
public struct LiveWallRPCTransport: WallRPCTransport, Sendable {
    private let rpc: RPCClient

    public init(rpc: RPCClient) {
        self.rpc = rpc
    }

    public func pairWall(_ submission: PairWallSubmission) async throws -> Guildhall_V1_PairWallResponse {
        var req = Guildhall_V1_PairWallRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.pairingCode = WallPairingCode.normalize(submission.pairingCode)
        req.name = submission.name
        req.scope = submission.scope
        req.mode = submission.mode.protoValue
        if let ambientStart = submission.ambientStart, !ambientStart.isEmpty {
            req.ambientStart = ambientStart
        }
        req.language = submission.language.rawValue
        req.appVersion = submission.appVersion
        return try await rpc.pairWall(req)
    }

    public func getWallSnapshot(wallToken: String) async throws -> Guildhall_V1_WallSnapshot? {
        let resp = try await rpc.getWallSnapshot(wallToken: wallToken)
        return resp.hasSnapshot ? resp.snapshot : nil
    }
}

/// Friendly 8 GB hub guidance model (never carries raw `wall_on_hub` code in user-facing fields).
public struct WallHubBlockedGuidance: Sendable, Equatable {
    public let title: String
    public let body: String
    public let wallURL: String

    public init(title: String, body: String, wallURL: String) {
        self.title = title
        self.body = body
        self.wallURL = wallURL
    }
}

// MARK: - Pairing & Session Lifecycle Controller

@Observable
@MainActor
public final class WallPairingController {
    public private(set) var phase: WallConnectionPhase = .unpaired
    public private(set) var credential: WallCredential?
    public private(set) var activePairingCode: String = ""
    public var enteredPairingCode: String = ""
    public private(set) var pairingCodeExpiresAt: Date?
    public private(set) var pairingErrorMessage: String?
    public private(set) var isPairingInFlight: Bool = false
    public private(set) var revokedNoticeVisible: Bool = false
    public private(set) var hubBlockedGuidance: WallHubBlockedGuidance?

    public let hubBaseURL: String
    public let appVersion: String
    public var locale: GuildLocale

    private let credentialStore: any WallCredentialStore
    private let snapshotCache: any WallSnapshotCache
    private let rpcTransport: (any WallRPCTransport)?
    private let nowProvider: @Sendable () -> Date
    private let randomBytesProvider: @Sendable (Int) -> [UInt8]
    private var refreshTask: Task<Void, Never>?

    public init(
        hubBaseURL: String = "https://guildhall.local",
        appVersion: String = "1.0.0-tvos",
        locale: GuildLocale = .en,
        credentialStore: any WallCredentialStore = InMemoryWallCredentialStore(),
        snapshotCache: any WallSnapshotCache = InMemoryWallSnapshotCache(),
        rpcTransport: (any WallRPCTransport)? = nil,
        nowProvider: @escaping @Sendable () -> Date = { Date() },
        randomBytesProvider: @escaping @Sendable (Int) -> [UInt8] = WallPairingCode.defaultRandomBytes
    ) {
        self.hubBaseURL = hubBaseURL
        self.appVersion = appVersion
        self.locale = locale
        self.credentialStore = credentialStore
        self.snapshotCache = snapshotCache
        self.rpcTransport = rpcTransport
        self.nowProvider = nowProvider
        self.randomBytesProvider = randomBytesProvider
    }

    /// Resolves `/wall/` web fallback URL shown in guidance screens.
    public var resolvedWebWallURL: String {
        let trimmed = hubBaseURL.trimmingCharacters(in: .whitespacesAndNewlines)
            .replacingOccurrences(of: #"/+$"#, with: "", options: .regularExpression)
        guard !trimmed.isEmpty else { return "https://guildhall.local/wall/" }
        return trimmed.hasSuffix("/wall") ? "\(trimmed)/" : "\(trimmed)/wall/"
    }

    /// Boots the pairing controller: restores saved Keychain credential and cached snapshot if paired,
    /// otherwise enters `.unpaired` with a fresh 6-character pairing code.
    public func boot(into store: TVWallStore) {
        if let saved = try? credentialStore.load(), !saved.wallToken.isEmpty {
            self.credential = saved
            self.locale = saved.language
            self.revokedNoticeVisible = false
            self.hubBlockedGuidance = nil
            self.phase = .connecting
            store.applyDeviceConfiguration(
                mode: saved.mode,
                ambientStart: saved.ambientStart,
                locale: saved.language
            )
            if let cached = snapshotCache.load(), cached.base.hasSnapshot {
                store.restoreCachedState(cached)
            }
            return
        }
        enterPairingScreen(revokedNotice: false)
    }

    /// Transitions to the pairing screen and generates a fresh 6-character code (10-min TTL).
    public func enterPairingScreen(revokedNotice: Bool = false) {
        refreshTask?.cancel()
        refreshTask = nil
        credential = nil
        pairingErrorMessage = nil
        hubBlockedGuidance = nil
        revokedNoticeVisible = revokedNotice
        phase = revokedNotice ? .revoked : .unpaired
        regeneratePairingCode()
    }

    /// Generates a new 6-character code and schedules automatic 10-minute refresh.
    public func regeneratePairingCode() {
        refreshTask?.cancel()
        let code = WallPairingCode.generate(randomBytes: randomBytesProvider)
        activePairingCode = code
        pairingCodeExpiresAt = nowProvider().addingTimeInterval(WallConstants.pairingCodeTTLSeconds)
        pairingErrorMessage = nil

        let ttlNs = UInt64(WallConstants.pairingCodeTTLSeconds * 1_000_000_000)
        refreshTask = Task { @MainActor [weak self] in
            do {
                try await Task.sleep(nanoseconds: ttlNs)
            } catch {
                return
            }
            guard let self, !Task.isCancelled else { return }
            if self.phase == .unpaired || self.phase == .revoked {
                self.regeneratePairingCode()
            }
        }
    }

    /// Submits a 6-character pairing code via `AuthService.PairWall` (defaulting to `WALL_MODE_FULL` per R51).
    /// Persists the returned wall token securely into Keychain and hydrates the initial snapshot into `store`.
    @discardableResult
    public func submitPairing(
        code rawCode: String? = nil,
        name: String = "Team room TV",
        scope: String = "all",
        mode: WallEffectiveMode = .full,
        ambientStart: String? = WallConstants.defaultAmbientStart,
        into store: TVWallStore
    ) async -> Bool {
        let candidate = WallPairingCode.normalize(
            rawCode ?? (enteredPairingCode.isEmpty ? activePairingCode : enteredPairingCode)
        )
        guard WallPairingCode.isValid(candidate) else {
            pairingErrorMessage = WallL10n.copy(.pairingCodeInvalid, locale: locale)
            return false
        }
        guard let rpcTransport else {
            pairingErrorMessage = WallL10n.copy(.pairingCodeInvalid, locale: locale)
            return false
        }

        isPairingInFlight = true
        pairingErrorMessage = nil
        defer { isPairingInFlight = false }

        do {
            let submission = PairWallSubmission(
                pairingCode: candidate,
                name: name,
                scope: scope,
                mode: mode,
                ambientStart: ambientStart,
                language: locale,
                appVersion: appVersion
            )
            let resp = try await rpcTransport.pairWall(submission)
            guard !resp.wallToken.isEmpty else {
                pairingErrorMessage = WallL10n.copy(.pairingCodeInvalid, locale: locale)
                return false
            }

            let resolvedMode: WallEffectiveMode = resp.hasWall
                ? WallEffectiveMode.from(resp.wall.mode)
                : mode
            let resolvedAmbient: String?
            if resp.hasWall {
                resolvedAmbient = resp.wall.hasAmbientStart ? resp.wall.ambientStart : ambientStart
            } else {
                resolvedAmbient = ambientStart
            }

            let newCred = WallCredential(
                wallID: resp.hasWall && !resp.wall.id.isEmpty ? resp.wall.id : "wall_\(candidate.lowercased())",
                wallToken: resp.wallToken,
                hubBaseURL: hubBaseURL,
                name: resp.hasWall && !resp.wall.name.isEmpty ? resp.wall.name : name,
                scope: resp.hasWall && !resp.wall.scope.isEmpty ? resp.wall.scope : scope,
                mode: resolvedMode,
                ambientStart: resolvedAmbient,
                language: locale
            )
            try credentialStore.save(newCred)
            self.credential = newCred
            self.revokedNoticeVisible = false
            self.hubBlockedGuidance = nil
            self.enteredPairingCode = ""
            self.refreshTask?.cancel()
            self.refreshTask = nil
            self.phase = .connecting

            store.applyDeviceConfiguration(
                mode: newCred.mode,
                ambientStart: newCred.ambientStart,
                locale: newCred.language
            )

            // Hydrate initial snapshot immediately so the wall renders within < 2 s.
            if let snap = try await rpcTransport.getWallSnapshot(wallToken: newCred.wallToken) {
                store.applySnapshotProto(snap, seq: 1)
                snapshotCache.save(store.rawState)
                self.phase = .connected
            }
            return true
        } catch let err as GuildError {
            if err.reason == .wallOnHub {
                showWallOnHubGuidance(wallURL: err.params["wallUrl"] ?? err.params["wall_url"] ?? err.link)
                return false
            }
            if err.reason == .deviceRevoked {
                handleRevoked(store: store)
                return false
            }
            pairingErrorMessage = WallL10n.copy(.pairingCodeInvalid, locale: locale)
            return false
        } catch {
            pairingErrorMessage = WallL10n.copy(.pairingCodeInvalid, locale: locale)
            return false
        }
    }

    /// Displays friendly 8 GB hub guidance (`wall.onHub.guidance`) — NEVER renders raw `wall_on_hub`.
    public func showWallOnHubGuidance(wallURL: String? = nil) {
        refreshTask?.cancel()
        refreshTask = nil
        let targetURL = (wallURL?.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty == false)
            ? wallURL!.trimmingCharacters(in: .whitespacesAndNewlines)
            : resolvedWebWallURL
        let copy = WallL10n.onHubGuidance(wallURL: targetURL, locale: locale)
        hubBlockedGuidance = WallHubBlockedGuidance(title: copy.title, body: copy.body, wallURL: targetURL)
        credential = nil
        pairingErrorMessage = nil
        phase = .hubBlocked
    }

    /// Updates stream connection phase (`connecting` / `connected` / `reconnecting` / `revoked`).
    public func updateStreamPhase(_ state: StreamConnectionState, store: TVWallStore) {
        switch state {
        case .connected:
            guard credential != nil else { return }
            phase = .connected
        case .reconnecting:
            guard credential != nil else { return }
            phase = .reconnecting
        case .connecting:
            guard credential != nil else { return }
            phase = store.rawState.base.hasSnapshot ? .reconnecting : .connecting
        case .revoked:
            handleRevoked(store: store)
        case .disconnected:
            if credential != nil {
                phase = .reconnecting
            }
        }
    }

    /// Immediately handles revocation (close code `4003`, `device_revoked`, or admin RevokeWall):
    /// wipes Keychain wall token & cached snapshot (Master Plan C33), resets `TVWallStore`,
    /// and transitions to `.revoked` screen with a fresh 6-character pairing code.
    public func handleRevoked(store: TVWallStore) {
        try? credentialStore.clear()
        snapshotCache.clear()
        store.reset()
        enterPairingScreen(revokedNotice: true)
    }

    /// Persists the latest wall snapshot while actively paired (skipped when unpaired/revoked).
    public func persistSnapshotIfPaired(_ state: WallState) {
        guard credential != nil,
              state.base.hasSnapshot,
              phase != .revoked,
              phase != .unpaired,
              phase != .hubBlocked
        else {
            return
        }
        snapshotCache.save(state)
    }

    public func stopTimers() {
        refreshTask?.cancel()
        refreshTask = nil
    }
}
