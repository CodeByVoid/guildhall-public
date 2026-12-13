// GuildKitCore — Canonical error reasons, ADR 0013 alias mapping, and GuildError.
// Spec: Dev Plan §2.6; contracts/errors.md; ADR 0013; R1.

import Connect
import Foundation
import SwiftProtobuf

/// Canonical lower_snake wire error reasons listed in `contracts/errors.md` (R1).
public enum ErrorReason: Sendable, Hashable, CustomStringConvertible {
    // unauthenticated
    case tokenExpired
    case deviceRevoked
    case reauthRequired

    // permission_denied
    case role
    case privateThread
    case redLine
    case policy(String)
    case notProvisioned
    case memberDeactivated
    case superAdminOnly
    case ownerOnly
    case selfConfirm
    case selfGrant
    case grantNotAllowed
    case desktopRequired
    case releaseManagerRequired
    case devinfoPathNotAllowed

    // invalid_argument
    case settingInvalid(String)
    case windowInvalid
    case urlInvalid
    case secretRequired
    case templateMissingProject

    // already_exists
    case clientMsgID
    case nodeNameTaken

    // aborted
    case versionConflict

    // failed_precondition
    case threadBusyForSteer
    case lockHeld
    case staleFencingToken
    case unrecordedCommit
    case secretDetected
    case clientTooOld
    case hubRecovering
    case secretsLocked
    case killSwitch
    case termsCheckMissing
    case profileLimit
    case profileExceedsHardware
    case noWindowsBuilder
    case noTrustedWindowsSigner
    case noWindowsSigningRoute
    case noHeavyBuilder
    case heavyWindow
    case nodeOffline
    case signingNotAllowed
    case signingNotAllowedHere
    case devinfoPinUnverified
    case signoffRequired
    case developerAccountUnconfirmed
    case channelDisabled
    case privacyAckRequired
    case crashReportsOff
    case ownerCannotBeDeactivated
    case ownerProtected
    case lastSuperAdmin
    case transferTargetInvalid
    case transferExpired
    case ownershipTransferPending
    case twoPersonPending
    case runnerUntested
    case checkRequired
    case checkStale
    case testRequired
    case testRunning
    case providerNotImplemented
    case wallOnHub
    case noHeavyJobs
    case windowNotNeeded
    case noReleaseManager

    // resource_exhausted
    case rateLimit
    case budgetCap
    case quota
    case diskGuard
    case memoryGuard
    case bodyTooLarge
    case queueFull

    // unavailable
    case backendDown
    case hermesStarting
    case feishuUnreachable
    case storeBusy

    // generic / build job end & wait reasons
    case memoryBudgetExceeded
    case bundleTooLarge
    case toolchainMissing
    case prepareFailed
    case power
    case exclusiveWindow
    case devinfoPinMissing
    case devinfoFetchFailed
    case devinfoVerifyFailed
    case devinfoAppUnknown
    case matchReadonlyFailed
    case credentialExpired
    case signingTicketInvalid
    case signingApprovalRequired
    case signingRefNotAllowed
    case signingNodeNotTrusted
    case signerKeyUnavailable
    case signerCleanupFailed
    case windowsSigningTestFailed
    case nodeCertRevoked
    case externalSigningRefused
    case externalSigningTimeout

    case internalError
    case unknown(String)

    /// Alias map per ADR 0013 and `contracts/errors.md` "Aliases (never emitted)".
    public static let aliasToCanonical: [String: String] = [
        "privacy_notice_required": "privacy_ack_required",
        "two_person_required": "self_confirm",
        "self_approval": "self_confirm",
        "transfer_pending": "ownership_transfer_pending",
        "account_deactivated": "member_deactivated",
        "check_not_passed": "check_required",
        "last_check_failed": "check_required",
        "provider_not_available": "provider_not_implemented",
        "windows_provider_not_implemented": "provider_not_implemented",
        "step_up_required": "reauth_required",
        "setting_version_conflict": "version_conflict",
        "failed_precondition/version_conflict": "version_conflict",
        "not_release_manager": "release_manager_required",
        "play_channel_disabled": "channel_disabled",
    ]

    /// Normalizes a raw wire reason (mapping any ADR 0013 alias or UPPER_SNAKE form to canonical lower_snake).
    public static func canonicalize(_ raw: String) -> String {
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        let lowered = trimmed.lowercased()
        if let mapped = aliasToCanonical[lowered] {
            return mapped
        }
        return lowered
    }

    public init(rawReason: String) {
        let canonical = Self.canonicalize(rawReason)
        if canonical.hasPrefix("policy:") {
            self = .policy(String(canonical.dropFirst("policy:".count)))
            return
        }
        if canonical.hasPrefix("setting_invalid:") {
            self = .settingInvalid(String(canonical.dropFirst("setting_invalid:".count)))
            return
        }
        switch canonical {
        case "token_expired": self = .tokenExpired
        case "device_revoked": self = .deviceRevoked
        case "reauth_required": self = .reauthRequired
        case "role": self = .role
        case "private_thread": self = .privateThread
        case "red_line": self = .redLine
        case "not_provisioned": self = .notProvisioned
        case "member_deactivated": self = .memberDeactivated
        case "super_admin_only": self = .superAdminOnly
        case "owner_only": self = .ownerOnly
        case "self_confirm": self = .selfConfirm
        case "self_grant": self = .selfGrant
        case "grant_not_allowed": self = .grantNotAllowed
        case "desktop_required": self = .desktopRequired
        case "release_manager_required": self = .releaseManagerRequired
        case "devinfo_path_not_allowed": self = .devinfoPathNotAllowed
        case "window_invalid": self = .windowInvalid
        case "url_invalid": self = .urlInvalid
        case "secret_required": self = .secretRequired
        case "template_missing_project": self = .templateMissingProject
        case "client_msg_id": self = .clientMsgID
        case "node_name_taken": self = .nodeNameTaken
        case "version_conflict": self = .versionConflict
        case "thread_busy_for_steer": self = .threadBusyForSteer
        case "lock_held": self = .lockHeld
        case "stale_fencing_token": self = .staleFencingToken
        case "unrecorded_commit": self = .unrecordedCommit
        case "secret_detected": self = .secretDetected
        case "client_too_old": self = .clientTooOld
        case "hub_recovering": self = .hubRecovering
        case "secrets_locked": self = .secretsLocked
        case "kill_switch": self = .killSwitch
        case "terms_check_missing": self = .termsCheckMissing
        case "profile_limit": self = .profileLimit
        case "profile_exceeds_hardware": self = .profileExceedsHardware
        case "no_windows_builder": self = .noWindowsBuilder
        case "no_trusted_windows_signer": self = .noTrustedWindowsSigner
        case "no_windows_signing_route": self = .noWindowsSigningRoute
        case "no_heavy_builder": self = .noHeavyBuilder
        case "heavy_window": self = .heavyWindow
        case "node_offline": self = .nodeOffline
        case "signing_not_allowed": self = .signingNotAllowed
        case "signing_not_allowed_here": self = .signingNotAllowedHere
        case "devinfo_pin_unverified": self = .devinfoPinUnverified
        case "signoff_required": self = .signoffRequired
        case "developer_account_unconfirmed": self = .developerAccountUnconfirmed
        case "channel_disabled": self = .channelDisabled
        case "privacy_ack_required": self = .privacyAckRequired
        case "crash_reports_off": self = .crashReportsOff
        case "owner_cannot_be_deactivated": self = .ownerCannotBeDeactivated
        case "owner_protected": self = .ownerProtected
        case "last_super_admin": self = .lastSuperAdmin
        case "transfer_target_invalid": self = .transferTargetInvalid
        case "transfer_expired": self = .transferExpired
        case "ownership_transfer_pending": self = .ownershipTransferPending
        case "two_person_pending": self = .twoPersonPending
        case "runner_untested": self = .runnerUntested
        case "check_required": self = .checkRequired
        case "check_stale": self = .checkStale
        case "test_required": self = .testRequired
        case "test_running": self = .testRunning
        case "provider_not_implemented": self = .providerNotImplemented
        case "wall_on_hub": self = .wallOnHub
        case "no_heavy_jobs": self = .noHeavyJobs
        case "window_not_needed": self = .windowNotNeeded
        case "no_release_manager": self = .noReleaseManager
        case "rate_limit": self = .rateLimit
        case "budget_cap": self = .budgetCap
        case "quota": self = .quota
        case "disk_guard": self = .diskGuard
        case "memory_guard": self = .memoryGuard
        case "body_too_large": self = .bodyTooLarge
        case "queue_full": self = .queueFull
        case "backend_down": self = .backendDown
        case "hermes_starting": self = .hermesStarting
        case "feishu_unreachable": self = .feishuUnreachable
        case "store_busy": self = .storeBusy
        case "memory_budget_exceeded": self = .memoryBudgetExceeded
        case "bundle_too_large": self = .bundleTooLarge
        case "toolchain_missing": self = .toolchainMissing
        case "prepare_failed": self = .prepareFailed
        case "power": self = .power
        case "exclusive_window": self = .exclusiveWindow
        case "devinfo_pin_missing": self = .devinfoPinMissing
        case "devinfo_fetch_failed": self = .devinfoFetchFailed
        case "devinfo_verify_failed": self = .devinfoVerifyFailed
        case "devinfo_app_unknown": self = .devinfoAppUnknown
        case "match_readonly_failed": self = .matchReadonlyFailed
        case "credential_expired": self = .credentialExpired
        case "signing_ticket_invalid": self = .signingTicketInvalid
        case "signing_approval_required": self = .signingApprovalRequired
        case "signing_ref_not_allowed": self = .signingRefNotAllowed
        case "signing_node_not_trusted": self = .signingNodeNotTrusted
        case "signer_key_unavailable": self = .signerKeyUnavailable
        case "signer_cleanup_failed": self = .signerCleanupFailed
        case "windows_signing_test_failed": self = .windowsSigningTestFailed
        case "node_cert_revoked": self = .nodeCertRevoked
        case "external_signing_refused": self = .externalSigningRefused
        case "external_signing_timeout": self = .externalSigningTimeout
        case "internal": self = .internalError
        default: self = .unknown(canonical)
        }
    }

    public var canonicalString: String {
        switch self {
        case .tokenExpired: return "token_expired"
        case .deviceRevoked: return "device_revoked"
        case .reauthRequired: return "reauth_required"
        case .role: return "role"
        case .privateThread: return "private_thread"
        case .redLine: return "red_line"
        case .policy(let name): return "policy:\(name)"
        case .notProvisioned: return "not_provisioned"
        case .memberDeactivated: return "member_deactivated"
        case .superAdminOnly: return "super_admin_only"
        case .ownerOnly: return "owner_only"
        case .selfConfirm: return "self_confirm"
        case .selfGrant: return "self_grant"
        case .grantNotAllowed: return "grant_not_allowed"
        case .desktopRequired: return "desktop_required"
        case .releaseManagerRequired: return "release_manager_required"
        case .devinfoPathNotAllowed: return "devinfo_path_not_allowed"
        case .settingInvalid(let key): return "setting_invalid:\(key)"
        case .windowInvalid: return "window_invalid"
        case .urlInvalid: return "url_invalid"
        case .secretRequired: return "secret_required"
        case .templateMissingProject: return "template_missing_project"
        case .clientMsgID: return "client_msg_id"
        case .nodeNameTaken: return "node_name_taken"
        case .versionConflict: return "version_conflict"
        case .threadBusyForSteer: return "thread_busy_for_steer"
        case .lockHeld: return "lock_held"
        case .staleFencingToken: return "stale_fencing_token"
        case .unrecordedCommit: return "unrecorded_commit"
        case .secretDetected: return "secret_detected"
        case .clientTooOld: return "client_too_old"
        case .hubRecovering: return "hub_recovering"
        case .secretsLocked: return "secrets_locked"
        case .killSwitch: return "kill_switch"
        case .termsCheckMissing: return "terms_check_missing"
        case .profileLimit: return "profile_limit"
        case .profileExceedsHardware: return "profile_exceeds_hardware"
        case .noWindowsBuilder: return "no_windows_builder"
        case .noTrustedWindowsSigner: return "no_trusted_windows_signer"
        case .noWindowsSigningRoute: return "no_windows_signing_route"
        case .noHeavyBuilder: return "no_heavy_builder"
        case .heavyWindow: return "heavy_window"
        case .nodeOffline: return "node_offline"
        case .signingNotAllowed: return "signing_not_allowed"
        case .signingNotAllowedHere: return "signing_not_allowed_here"
        case .devinfoPinUnverified: return "devinfo_pin_unverified"
        case .signoffRequired: return "signoff_required"
        case .developerAccountUnconfirmed: return "developer_account_unconfirmed"
        case .channelDisabled: return "channel_disabled"
        case .privacyAckRequired: return "privacy_ack_required"
        case .crashReportsOff: return "crash_reports_off"
        case .ownerCannotBeDeactivated: return "owner_cannot_be_deactivated"
        case .ownerProtected: return "owner_protected"
        case .lastSuperAdmin: return "last_super_admin"
        case .transferTargetInvalid: return "transfer_target_invalid"
        case .transferExpired: return "transfer_expired"
        case .ownershipTransferPending: return "ownership_transfer_pending"
        case .twoPersonPending: return "two_person_pending"
        case .runnerUntested: return "runner_untested"
        case .checkRequired: return "check_required"
        case .checkStale: return "check_stale"
        case .testRequired: return "test_required"
        case .testRunning: return "test_running"
        case .providerNotImplemented: return "provider_not_implemented"
        case .wallOnHub: return "wall_on_hub"
        case .noHeavyJobs: return "no_heavy_jobs"
        case .windowNotNeeded: return "window_not_needed"
        case .noReleaseManager: return "no_release_manager"
        case .rateLimit: return "rate_limit"
        case .budgetCap: return "budget_cap"
        case .quota: return "quota"
        case .diskGuard: return "disk_guard"
        case .memoryGuard: return "memory_guard"
        case .bodyTooLarge: return "body_too_large"
        case .queueFull: return "queue_full"
        case .backendDown: return "backend_down"
        case .hermesStarting: return "hermes_starting"
        case .feishuUnreachable: return "feishu_unreachable"
        case .storeBusy: return "store_busy"
        case .memoryBudgetExceeded: return "memory_budget_exceeded"
        case .bundleTooLarge: return "bundle_too_large"
        case .toolchainMissing: return "toolchain_missing"
        case .prepareFailed: return "prepare_failed"
        case .power: return "power"
        case .exclusiveWindow: return "exclusive_window"
        case .devinfoPinMissing: return "devinfo_pin_missing"
        case .devinfoFetchFailed: return "devinfo_fetch_failed"
        case .devinfoVerifyFailed: return "devinfo_verify_failed"
        case .devinfoAppUnknown: return "devinfo_app_unknown"
        case .matchReadonlyFailed: return "match_readonly_failed"
        case .credentialExpired: return "credential_expired"
        case .signingTicketInvalid: return "signing_ticket_invalid"
        case .signingApprovalRequired: return "signing_approval_required"
        case .signingRefNotAllowed: return "signing_ref_not_allowed"
        case .signingNodeNotTrusted: return "signing_node_not_trusted"
        case .signerKeyUnavailable: return "signer_key_unavailable"
        case .signerCleanupFailed: return "signer_cleanup_failed"
        case .windowsSigningTestFailed: return "windows_signing_test_failed"
        case .nodeCertRevoked: return "node_cert_revoked"
        case .externalSigningRefused: return "external_signing_refused"
        case .externalSigningTimeout: return "external_signing_timeout"
        case .internalError: return "internal"
        case .unknown(let value): return value
        }
    }

    public var description: String { canonicalString }
}

/// Canonical Connect status code mirror decoupled from Connect internals when needed.
public enum GuildErrorCode: String, Sendable, Hashable {
    case canceled
    case unknown
    case invalidArgument = "invalid_argument"
    case deadlineExceeded = "deadline_exceeded"
    case notFound = "not_found"
    case alreadyExists = "already_exists"
    case permissionDenied = "permission_denied"
    case resourceExhausted = "resource_exhausted"
    case failedPrecondition = "failed_precondition"
    case aborted
    case outOfRange = "out_of_range"
    case unimplemented
    case `internal`
    case unavailable
    case dataLoss = "data_loss"
    case unauthenticated

    public init(connectCode: Connect.Code) {
        switch connectCode {
        case .canceled: self = .canceled
        case .unknown: self = .unknown
        case .invalidArgument: self = .invalidArgument
        case .deadlineExceeded: self = .deadlineExceeded
        case .notFound: self = .notFound
        case .alreadyExists: self = .alreadyExists
        case .permissionDenied: self = .permissionDenied
        case .resourceExhausted: self = .resourceExhausted
        case .failedPrecondition: self = .failedPrecondition
        case .aborted: self = .aborted
        case .outOfRange: self = .outOfRange
        case .unimplemented: self = .unimplemented
        case .internalError: self = .internal
        case .unavailable: self = .unavailable
        case .dataLoss: self = .dataLoss
        case .unauthenticated: self = .unauthenticated
        case .ok: self = .unknown
        }
    }
}

public struct GuildFieldError: Sendable, Hashable {
    public let field: String
    public let reason: String
    public let message: String

    public init(field: String, reason: String, message: String) {
        self.field = field
        self.reason = reason
        self.message = message
    }
}

/// Structured Guild Hall RPC/stream error carrying `guildhall.v1.ErrorDetail` fields.
public struct GuildError: Error, Sendable, Hashable, LocalizedError {
    public let code: GuildErrorCode
    public let reason: ErrorReason
    public let rawReason: String
    public let message: String
    public let correlationID: String
    public let retryAfterMs: Int64?
    public let fieldErrors: [GuildFieldError]
    public let params: [String: String]
    public let link: String
    public let updateURL: String
    public let currentEntity: Data
    public let currentEntityType: String

    public init(
        code: GuildErrorCode,
        reason: ErrorReason,
        rawReason: String? = nil,
        message: String,
        correlationID: String = "",
        retryAfterMs: Int64? = nil,
        fieldErrors: [GuildFieldError] = [],
        params: [String: String] = [:],
        link: String = "",
        updateURL: String = "",
        currentEntity: Data = Data(),
        currentEntityType: String = ""
    ) {
        self.code = code
        self.reason = reason
        self.rawReason = rawReason ?? reason.canonicalString
        self.message = message
        self.correlationID = correlationID
        self.retryAfterMs = retryAfterMs
        self.fieldErrors = fieldErrors
        self.params = params
        self.link = link
        self.updateURL = updateURL
        self.currentEntity = currentEntity
        self.currentEntityType = currentEntityType
    }

    /// True when this error represents an optimistic-locking version mismatch (`aborted/version_conflict`).
    public var isVersionConflict: Bool {
        reason == .versionConflict
    }

    /// Decodes `currentEntity` into the given protobuf message type (supports binary protobuf and JSON UTF-8).
    public func decodedCurrentEntity<M: SwiftProtobuf.Message>(_ type: M.Type) -> M? {
        guard !currentEntity.isEmpty else { return nil }
        if let decoded = try? M(serializedBytes: currentEntity) {
            return decoded
        }
        if let decoded = try? M(jsonUTF8Bytes: currentEntity) {
            return decoded
        }
        return nil
    }

    public var errorDescription: String? {
        if correlationID.isEmpty {
            return message.isEmpty ? "\(code.rawValue)/\(reason.canonicalString)" : message
        }
        return "\(message) [\(correlationID)]"
    }

    /// Maps a `ConnectError` (with optional `guildhall.v1.ErrorDetail` payload) into `GuildError`.
    public static func from(connectError: ConnectError) -> GuildError {
        let code = GuildErrorCode(connectCode: connectError.code)
        let details: [Guildhall_V1_ErrorDetail] = connectError.unpackedDetails()
        if let detail = details.first {
            let raw = detail.reason
            let reason = ErrorReason(rawReason: raw.isEmpty ? code.rawValue : raw)
            // ADR 0013: failed_precondition/version_conflict normalizes to aborted/version_conflict.
            let normalizedCode: GuildErrorCode = (reason == .versionConflict && code == .failedPrecondition)
                ? .aborted
                : code
            return GuildError(
                code: normalizedCode,
                reason: reason,
                rawReason: raw,
                message: detail.message.isEmpty ? (connectError.message ?? "") : detail.message,
                correlationID: detail.correlationID,
                retryAfterMs: detail.hasRetryAfterMs ? detail.retryAfterMs : nil,
                fieldErrors: detail.fieldErrors.map {
                    GuildFieldError(field: $0.field, reason: $0.reason, message: $0.message)
                },
                params: detail.params,
                link: detail.link,
                updateURL: detail.updateURL,
                currentEntity: detail.currentEntity,
                currentEntityType: detail.currentEntityType
            )
        }
        let fallbackRaw = code == .internal ? "internal" : code.rawValue
        return GuildError(
            code: code,
            reason: ErrorReason(rawReason: fallbackRaw),
            rawReason: fallbackRaw,
            message: connectError.message ?? code.rawValue
        )
    }

    public static func from(streamError: Guildhall_V1_StreamError) -> GuildError {
        let code = GuildErrorCode(rawValue: streamError.code.lowercased()) ?? .unknown
        let raw = streamError.reason.isEmpty ? code.rawValue : streamError.reason
        return GuildError(
            code: code,
            reason: ErrorReason(rawReason: raw),
            rawReason: raw,
            message: streamError.message
        )
    }
}
