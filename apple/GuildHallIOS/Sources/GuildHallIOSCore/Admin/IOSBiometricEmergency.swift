// GuildHallIOSCore — P18 Level-E Emergency Admin Actions with LocalAuthentication biometric / passcode
// step-up re-authentication, P-256 ECDSA proof signing, live-only enforcement, and audit recording.
// Spec: Dev Plan §2.2 step 9, §9.13, §14.1 (level E), §16.11, WP-195, WP-206; Master Plan R36.

import CryptoKit
import Foundation
import GuildKitCore
import GuildKitL10n
import GuildKitNet
import Observation
#if canImport(LocalAuthentication)
import LocalAuthentication
#endif

/// Re-authentication method recorded in the emergency audit row (R36, WP-195).
public enum IOSReauthKind: String, Sendable, Equatable, Codable {
    case faceID = "face_id"
    case touchID = "touch_id"
    case passcode = "device_passcode"
    case deviceKey = "device_key"
}

/// Cryptographic re-authentication proof returned by `BiometricAuthenticator`.
public struct IOSBiometricReauthProof: Sendable, Equatable {
    public let deviceID: String
    public let client: String
    public let reauthKind: IOSReauthKind
    public let unixMs: Int64
    public let signatureDER: Data
    public let procedure: String
    public let idempotencyKey: String

    public init(
        deviceID: String,
        client: String,
        reauthKind: IOSReauthKind,
        unixMs: Int64,
        signatureDER: Data,
        procedure: String,
        idempotencyKey: String
    ) {
        self.deviceID = deviceID
        self.client = client
        self.reauthKind = reauthKind
        self.unixMs = unixMs
        self.signatureDER = signatureDER
        self.procedure = procedure
        self.idempotencyKey = idempotencyKey
    }

    public func toProto() -> Guildhall_V1_Reauth {
        var r = Guildhall_V1_Reauth()
        r.unixMs = unixMs
        r.signature = signatureDER
        return r
    }
}

/// Error outcomes from biometric / passcode step-up verification (§9.13).
public enum IOSBiometricAuthError: Error, Sendable, Equatable {
    case cancelled
    case biometryChanged
    case passcodeNotSet
    case failed(String)
}

/// Injectable Face ID / Touch ID / device passcode authenticator signing canonical emergency payloads.
public protocol BiometricAuthenticator: Sendable {
    func authenticateAndSign(
        reason: String,
        procedure: String,
        idempotencyKey: String,
        deviceID: String,
        client: String
    ) async throws -> IOSBiometricReauthProof
}

/// Production iOS/iPadOS `LocalAuthentication` (`LAContext`) authenticator with `.deviceOwnerAuthentication`
/// (Face ID / Touch ID + device passcode fallback) and P-256 ECDSA signing matching `backend/internal/api/auth.go`.
public final class LAContextBiometricAuthenticator: BiometricAuthenticator, Sendable {
    private let privateKey: P256.Signing.PrivateKey

    public init(privateKey: P256.Signing.PrivateKey = P256.Signing.PrivateKey()) {
        self.privateKey = privateKey
    }

    /// SPKI DER public key for `CompleteLoginRequest.device_info.reauth_public_key`.
    public var publicKeyDER: Data {
        privateKey.publicKey.derRepresentation
    }

    public func authenticateAndSign(
        reason: String,
        procedure: String,
        idempotencyKey: String,
        deviceID: String,
        client: String
    ) async throws -> IOSBiometricReauthProof {
        #if canImport(LocalAuthentication)
        let context = LAContext()
        var authError: NSError?
        guard context.canEvaluatePolicy(.deviceOwnerAuthentication, error: &authError) else {
            throw IOSBiometricAuthError.passcodeNotSet
        }
        let kind: IOSReauthKind
        switch context.biometryType {
        case .faceID: kind = .faceID
        case .touchID: kind = .touchID
        default: kind = .passcode
        }
        do {
            let success = try await context.evaluatePolicy(.deviceOwnerAuthentication, localizedReason: reason)
            guard success else { throw IOSBiometricAuthError.cancelled }
        } catch let err as LAError {
            switch err.code {
            case .userCancel, .appCancel, .systemCancel:
                throw IOSBiometricAuthError.cancelled
            case .passcodeNotSet:
                throw IOSBiometricAuthError.passcodeNotSet
            default:
                throw IOSBiometricAuthError.failed(err.localizedDescription)
            }
        }
        #else
        let kind: IOSReauthKind = .deviceKey
        #endif

        let unixMs = Int64(Date().timeIntervalSince1970 * 1000)
        let reauth = try EmergencyActionHelper.makeReauthProof(
            procedure: procedure,
            idempotencyKey: idempotencyKey,
            unixMs: unixMs,
            privateKey: privateKey
        )
        return IOSBiometricReauthProof(
            deviceID: deviceID,
            client: client,
            reauthKind: kind,
            unixMs: unixMs,
            signatureDER: reauth.signature,
            procedure: procedure,
            idempotencyKey: idempotencyKey
        )
    }
}

/// Deterministic real-CryptoKit P-256 authenticator for Swift Testing of biometric success, cancellation, and signature verification.
public final class DeterministicBiometricAuthenticator: BiometricAuthenticator, @unchecked Sendable {
    public enum Mode: Sendable, Equatable {
        case succeed(IOSReauthKind)
        case cancel
        case biometryChanged
        case passcodeNotSet
    }

    private let lock = NSLock()
    private var _mode: Mode
    private var _promptReasons: [String] = []
    public let privateKey: P256.Signing.PrivateKey

    public init(mode: Mode = .succeed(.faceID), privateKey: P256.Signing.PrivateKey = P256.Signing.PrivateKey()) {
        self._mode = mode
        self.privateKey = privateKey
    }

    public var mode: Mode {
        get { lock.withLock { _mode } }
        set { lock.withLock { _mode = newValue } }
    }

    public var promptReasons: [String] {
        lock.withLock { _promptReasons }
    }

    public var publicKey: P256.Signing.PublicKey {
        privateKey.publicKey
    }

    public func authenticateAndSign(
        reason: String,
        procedure: String,
        idempotencyKey: String,
        deviceID: String,
        client: String
    ) async throws -> IOSBiometricReauthProof {
        let currentMode: Mode = lock.withLock {
            _promptReasons.append(reason)
            return _mode
        }
        switch currentMode {
        case .cancel:
            throw IOSBiometricAuthError.cancelled
        case .biometryChanged:
            throw IOSBiometricAuthError.biometryChanged
        case .passcodeNotSet:
            throw IOSBiometricAuthError.passcodeNotSet
        case .succeed(let kind):
            let unixMs = Int64(Date().timeIntervalSince1970 * 1000)
            let reauth = try EmergencyActionHelper.makeReauthProof(
                procedure: procedure,
                idempotencyKey: idempotencyKey,
                unixMs: unixMs,
                privateKey: privateKey
            )
            return IOSBiometricReauthProof(
                deviceID: deviceID,
                client: client,
                reauthKind: kind,
                unixMs: unixMs,
                signatureDER: reauth.signature,
                procedure: procedure,
                idempotencyKey: idempotencyKey
            )
        }
    }
}

/// The EXACT 5 WP-195 / §9.13 emergency admin action families allowed on mobile P18 (Level E).
public enum IOSEmergencyAction: Sendable, Equatable, Hashable {
    case ackAlert(alertID: String, alertTitle: String, note: String?)
    case assignAlert(alertID: String, alertTitle: String, toMemberID: String, toMemberName: String, note: String?)
    case pauseQueue(reason: String)
    case resumeQueue
    case runHeavyJobsNow(reason: String)
    case drainNode(nodeID: String, nodeName: String)
    case enableNode(nodeID: String, nodeName: String)
    case killSwitch(on: Bool, scope: String, reason: String)

    /// Canonical Connect RPC procedure path matching `backend/internal/api/procedures.go`.
    public var procedure: String {
        switch self {
        case .ackAlert: return "/guildhall.v1.AdminService/AckAlert"
        case .assignAlert: return "/guildhall.v1.AdminService/AssignAlert"
        case .pauseQueue: return "/guildhall.v1.BuildService/PauseQueue"
        case .resumeQueue: return "/guildhall.v1.BuildService/ResumeQueue"
        case .runHeavyJobsNow: return "/guildhall.v1.AdminService/RunHeavyJobsNow"
        case .drainNode, .enableNode: return "/guildhall.v1.AdminService/DrainBuildNode"
        case .killSwitch: return "/guildhall.v1.AdminService/KillSwitch"
        }
    }

    public var auditActionName: String {
        switch self {
        case .ackAlert: return "alert.acked"
        case .assignAlert: return "alert.assigned"
        case .pauseQueue: return "queue.paused"
        case .resumeQueue: return "queue.resumed"
        case .runHeavyJobsNow: return "window.manual_started"
        case .drainNode: return "node.drained"
        case .enableNode: return "node.enabled"
        case .killSwitch(let on, _, _): return on ? "kill_switch.on" : "kill_switch.off"
        }
    }

    public var targetSummary: String {
        switch self {
        case .ackAlert(let id, _, _): return id
        case .assignAlert(let id, _, let toMemberID, _, _): return "\(id)->\(toMemberID)"
        case .pauseQueue, .resumeQueue: return "build_queue"
        case .runHeavyJobsNow: return "exclusive_window"
        case .drainNode(let id, _), .enableNode(let id, _): return id
        case .killSwitch(_, let scope, _): return scope
        }
    }

    /// Whether the confirmation sheet requires typing `"STOP"` / `"停止"` (Dev Plan §9.13).
    public var requiresStopWordConfirmation: Bool {
        if case .killSwitch(let on, let scope, _) = self {
            return on && scope.lowercased() == "all"
        }
        return false
    }

    /// Specific primary button title (NEVER "OK" or "Approve" per §9.13 & §0.2 item 13).
    public func primaryButtonTitle(locale: GuildLocale) -> String {
        switch self {
        case .ackAlert: return IOSL10n.string("ios.p18.action.ackAlert", locale: locale)
        case .assignAlert: return IOSL10n.string("ios.p18.action.assignAlert", locale: locale)
        case .pauseQueue: return IOSL10n.string("ios.p18.action.pauseQueue", locale: locale)
        case .resumeQueue: return IOSL10n.string("ios.p18.action.resumeQueue", locale: locale)
        case .runHeavyJobsNow: return IOSL10n.string("ios.p18.action.runHeavy", locale: locale)
        case .drainNode: return IOSL10n.string("ios.p18.action.drainNode", locale: locale)
        case .enableNode: return IOSL10n.string("ios.p18.action.enableNode", locale: locale)
        case .killSwitch(let on, _, _):
            return IOSL10n.string(on ? "ios.p18.action.killOn" : "ios.p18.action.killOff", locale: locale)
        }
    }

    /// Effect sentence shown in the confirmation sheet (§9.13, WP-195).
    public func effectSentence(locale: GuildLocale) -> String {
        switch self {
        case .ackAlert(_, let title, _):
            return IOSL10n.string("ios.p18.confirm.ackAlert", locale: locale, args: [title])
        case .assignAlert(_, let title, _, let name, _):
            return IOSL10n.string("ios.p18.confirm.assignAlert", locale: locale, args: [title, name])
        case .pauseQueue:
            return IOSL10n.string("ios.p18.confirm.pauseQueue", locale: locale)
        case .resumeQueue:
            return IOSL10n.string("ios.p18.confirm.resumeQueue", locale: locale)
        case .runHeavyJobsNow:
            return IOSL10n.string("ios.p18.confirm.runHeavy", locale: locale)
        case .drainNode(_, let nodeName):
            return IOSL10n.string("ios.p18.confirm.drainNode", locale: locale, args: [nodeName])
        case .enableNode(_, let nodeName):
            return IOSL10n.string("ios.p18.confirm.enableNode", locale: locale, args: [nodeName])
        case .killSwitch(let on, let scope, _):
            return IOSL10n.string(
                on ? "ios.p18.confirm.killOn" : "ios.p18.confirm.killOff",
                locale: locale,
                args: [scope]
            )
        }
    }

    /// Checks local role gate per §9.13 and R36.
    public func isAllowed(for roles: IOSMemberRoleSet) -> Bool {
        switch self {
        case .ackAlert, .assignAlert:
            return roles.canAckOrAssignAlerts
        case .pauseQueue, .resumeQueue:
            return roles.canPauseOrResumeQueue
        case .runHeavyJobsNow:
            return roles.canRunHeavyJobsNow
        case .drainNode, .enableNode:
            return roles.canDrainOrEnableNode
        case .killSwitch(let on, let scope, _):
            if !on && scope.lowercased() == "all" {
                return roles.canReleaseKillSwitchAll
            }
            return roles.canToggleKillSwitchScoped
        }
    }
}

/// Audit entry emitted for every completed Level-E emergency action (WP-195, WP-206).
public struct IOSEmergencyAuditRecord: Identifiable, Sendable, Equatable, Codable {
    public let id: String
    public let actorID: String
    public let actorName: String
    public let action: String
    public let target: String
    public let deviceID: String
    public let client: String
    public let reauthKind: IOSReauthKind
    public let timestampMs: Int64
    public let signatureDER: Data

    public init(
        id: String = GuildULID.generate(prefix: "aud_"),
        actorID: String,
        actorName: String,
        action: String,
        target: String,
        deviceID: String,
        client: String,
        reauthKind: IOSReauthKind,
        timestampMs: Int64,
        signatureDER: Data
    ) {
        self.id = id
        self.actorID = actorID
        self.actorName = actorName
        self.action = action
        self.target = target
        self.deviceID = deviceID
        self.client = client
        self.reauthKind = reauthKind
        self.timestampMs = timestampMs
        self.signatureDER = signatureDER
    }
}

/// Live-only execution gateway for the 5 WP-195 emergency actions (NEVER touches `OutboxStore`).
public protocol IOSEmergencyAdminGateway: Sendable {
    func execute(action: IOSEmergencyAction, proof: IOSBiometricReauthProof) async throws
}

/// Live Connect-RPC gateway sending signed `Guildhall_V1_Reauth` over `GuildKitNet.RPCClient`.
public final class RPCEmergencyAdminGateway: IOSEmergencyAdminGateway, Sendable {
    private let rpc: RPCClient

    public init(rpc: RPCClient) {
        self.rpc = rpc
    }

    public func execute(action: IOSEmergencyAction, proof: IOSBiometricReauthProof) async throws {
        let reauth = proof.toProto()
        switch action {
        case .ackAlert(let alertID, _, let note):
            var req = Guildhall_V1_AckAlertRequest()
            req.idempotencyKey = proof.idempotencyKey
            req.alertID = alertID
            if let note, !note.isEmpty { req.note = note }
            req.reauth = reauth
            let immutable = req
            _ = try await rpc.execute { headers in
                await rpc.adminService.ackAlert(request: immutable, headers: headers)
            }

        case .assignAlert(let alertID, _, let toMemberID, _, let note):
            var req = Guildhall_V1_AssignAlertRequest()
            req.idempotencyKey = proof.idempotencyKey
            req.alertID = alertID
            req.toMemberID = toMemberID
            if let note, !note.isEmpty { req.note = note }
            req.reauth = reauth
            let immutable = req
            _ = try await rpc.execute { headers in
                await rpc.adminService.assignAlert(request: immutable, headers: headers)
            }

        case .pauseQueue(let reason):
            var req = Guildhall_V1_PauseQueueRequest()
            req.idempotencyKey = proof.idempotencyKey
            req.reason = reason
            req.reauth = reauth
            let immutable = req
            _ = try await rpc.execute { headers in
                await rpc.buildService.pauseQueue(request: immutable, headers: headers)
            }

        case .resumeQueue:
            var req = Guildhall_V1_ResumeQueueRequest()
            req.idempotencyKey = proof.idempotencyKey
            req.reauth = reauth
            let immutable = req
            _ = try await rpc.execute { headers in
                await rpc.buildService.resumeQueue(request: immutable, headers: headers)
            }

        case .runHeavyJobsNow(let reason):
            var req = Guildhall_V1_RunHeavyJobsNowRequest()
            req.idempotencyKey = proof.idempotencyKey
            req.reason = reason
            req.reauth = reauth
            let immutable = req
            _ = try await rpc.execute { headers in
                await rpc.adminService.runHeavyJobsNow(request: immutable, headers: headers)
            }

        case .drainNode(let nodeID, _):
            var req = Guildhall_V1_DrainBuildNodeRequest()
            req.idempotencyKey = proof.idempotencyKey
            req.nodeID = nodeID
            req.enable = false
            req.reauth = reauth
            let immutable = req
            _ = try await rpc.execute { headers in
                await rpc.adminService.drainBuildNode(request: immutable, headers: headers)
            }

        case .enableNode(let nodeID, _):
            var req = Guildhall_V1_DrainBuildNodeRequest()
            req.idempotencyKey = proof.idempotencyKey
            req.nodeID = nodeID
            req.enable = true
            req.reauth = reauth
            let immutable = req
            _ = try await rpc.execute { headers in
                await rpc.adminService.drainBuildNode(request: immutable, headers: headers)
            }

        case .killSwitch(let on, let scope, let reason):
            var req = Guildhall_V1_KillSwitchRequest()
            req.idempotencyKey = proof.idempotencyKey
            req.on = on
            req.scope = scope
            req.reason = reason
            req.reauth = reauth
            let immutable = req
            _ = try await rpc.execute { headers in
                await rpc.adminService.killSwitch(request: immutable, headers: headers)
            }
        }
    }
}

/// Controller driving P18 Level-E confirmation sheet + biometric step-up + audit recording.
/// Holds NO reference to `OutboxStore` so emergency actions can NEVER be queued offline (§16.11).
@Observable
@MainActor
public final class IOSEmergencyAdminController {
    public private(set) var pendingAction: IOSEmergencyAction?
    public var typedStopWord: String = ""
    public private(set) var isExecuting: Bool = false
    public private(set) var lastError: String?
    public private(set) var auditEntries: [IOSEmergencyAuditRecord] = []

    public var clientKind: String
    public var deviceID: String
    private let authenticator: any BiometricAuthenticator
    private var gateway: (any IOSEmergencyAdminGateway)?

    public init(
        authenticator: any BiometricAuthenticator = LAContextBiometricAuthenticator(),
        gateway: (any IOSEmergencyAdminGateway)? = nil,
        clientKind: String = "ios",
        deviceID: String = GuildULID.generate(prefix: "dev_")
    ) {
        self.authenticator = authenticator
        self.gateway = gateway
        self.clientKind = clientKind
        self.deviceID = deviceID
    }

    public func attachGateway(_ gateway: any IOSEmergencyAdminGateway) {
        self.gateway = gateway
    }

    /// Opens the confirmation sheet after verifying live connectivity & local role gate.
    @discardableResult
    public func requestConfirmation(
        for action: IOSEmergencyAction,
        roles: IOSMemberRoleSet,
        isOnline: Bool,
        locale: GuildLocale
    ) -> Bool {
        lastError = nil
        guard isOnline else {
            lastError = IOSL10n.string("ios.p18.error.offline", locale: locale)
            return false
        }
        guard action.isAllowed(for: roles) else {
            if case .killSwitch(false, let scope, _) = action, scope.lowercased() == "all" {
                lastError = IOSL10n.string("ios.p18.error.superAdminRequired", locale: locale)
            } else {
                lastError = IOSL10n.string("admin.emergency.denied", locale: locale)
            }
            return false
        }
        typedStopWord = ""
        pendingAction = action
        return true
    }

    /// Cancels the confirmation sheet — mutates NOTHING and writes ZERO audit rows.
    public func cancelConfirmation() {
        pendingAction = nil
        typedStopWord = ""
    }

    /// Validates stop-word (if required), performs biometric/passcode re-auth, executes live RPC,
    /// invokes `onCommitted`, and appends an audit entry naming `device` and `client`.
    @discardableResult
    public func confirmPendingAction(
        actorID: String,
        actorName: String,
        roles: IOSMemberRoleSet,
        isOnline: Bool,
        locale: GuildLocale,
        onCommitted: @MainActor (IOSEmergencyAction, IOSEmergencyAuditRecord) -> Void = { _, _ in }
    ) async -> IOSEmergencyAuditRecord? {
        guard let action = pendingAction else { return nil }
        guard isOnline else {
            lastError = IOSL10n.string("ios.p18.error.offline", locale: locale)
            return nil
        }
        guard action.isAllowed(for: roles) else {
            lastError = IOSL10n.string("admin.emergency.denied", locale: locale)
            return nil
        }
        if action.requiresStopWordConfirmation {
            let trimmed = typedStopWord.trimmingCharacters(in: .whitespacesAndNewlines)
            if trimmed != "STOP" && trimmed != "停止" {
                lastError = IOSL10n.string(
                    "ios.p18.kill.typeWordPrompt",
                    locale: locale,
                    args: [IOSL10n.string("ios.p18.kill.confirmWord", locale: locale)]
                )
                return nil
            }
        }

        isExecuting = true
        lastError = nil
        defer { isExecuting = false }

        do {
            let idemKey = GuildUUIDv7.generate()
            let reason = IOSL10n.string("ios.p18.reauth.reason", locale: locale)
            let proof = try await authenticator.authenticateAndSign(
                reason: reason,
                procedure: action.procedure,
                idempotencyKey: idemKey,
                deviceID: deviceID,
                client: clientKind
            )
            if let gateway {
                try await EmergencyActionHelper.executeLive(isHubReachable: isOnline) {
                    try await gateway.execute(action: action, proof: proof)
                }
            }
            let record = IOSEmergencyAuditRecord(
                actorID: actorID,
                actorName: actorName,
                action: action.auditActionName,
                target: action.targetSummary,
                deviceID: proof.deviceID,
                client: proof.client,
                reauthKind: proof.reauthKind,
                timestampMs: proof.unixMs,
                signatureDER: proof.signatureDER
            )
            auditEntries.insert(record, at: 0)
            pendingAction = nil
            typedStopWord = ""
            onCommitted(action, record)
            return record
        } catch IOSBiometricAuthError.cancelled {
            lastError = IOSL10n.string("ios.p18.error.cancelled", locale: locale)
            pendingAction = nil
            typedStopWord = ""
            return nil
        } catch IOSBiometricAuthError.biometryChanged {
            lastError = IOSL10n.string("admin.emergency.reenrol", locale: locale)
            return nil
        } catch IOSBiometricAuthError.passcodeNotSet {
            lastError = IOSL10n.string("admin.emergency.noLock", locale: locale)
            return nil
        } catch {
            lastError = error.localizedDescription
            return nil
        }
    }
}
