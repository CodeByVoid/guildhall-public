package com.guildhall.core.model

import com.connectrpc.Code
import com.connectrpc.ConnectException
import com.guildhall.v1.ErrorDetail
import com.guildhall.v1.StreamError

/**
 * Canonical lower_snake wire error reasons listed in `contracts/errors.md` (R1, ADR 0013).
 */
sealed class ErrorReason {
    // unauthenticated
    data object TokenExpired : ErrorReason()
    data object DeviceRevoked : ErrorReason()
    data object ReauthRequired : ErrorReason()

    // permission_denied
    data object Role : ErrorReason()
    data object PrivateThread : ErrorReason()
    data object RedLine : ErrorReason()
    data class Policy(val name: String) : ErrorReason()
    data object NotProvisioned : ErrorReason()
    data object MemberDeactivated : ErrorReason()
    data object SuperAdminOnly : ErrorReason()
    data object OwnerOnly : ErrorReason()
    data object SelfConfirm : ErrorReason()
    data object SelfGrant : ErrorReason()
    data object GrantNotAllowed : ErrorReason()
    data object DesktopRequired : ErrorReason()
    data object ReleaseManagerRequired : ErrorReason()
    data object DevinfoPathNotAllowed : ErrorReason()

    // invalid_argument
    data class SettingInvalid(val key: String) : ErrorReason()
    data object WindowInvalid : ErrorReason()
    data object UrlInvalid : ErrorReason()
    data object SecretRequired : ErrorReason()
    data object TemplateMissingProject : ErrorReason()

    // already_exists
    data object ClientMsgId : ErrorReason()
    data object NodeNameTaken : ErrorReason()

    // aborted
    data object VersionConflict : ErrorReason()

    // failed_precondition
    data object ThreadBusyForSteer : ErrorReason()
    data object LockHeld : ErrorReason()
    data object StaleFencingToken : ErrorReason()
    data object UnrecordedCommit : ErrorReason()
    data object SecretDetected : ErrorReason()
    data object ClientTooOld : ErrorReason()
    data object HubRecovering : ErrorReason()
    data object SecretsLocked : ErrorReason()
    data object KillSwitch : ErrorReason()
    data object TermsCheckMissing : ErrorReason()
    data object ProfileLimit : ErrorReason()
    data object ProfileExceedsHardware : ErrorReason()
    data object NoHeavyBuilder : ErrorReason()
    data object HeavyWindow : ErrorReason()
    data object NodeOffline : ErrorReason()
    data object DeveloperAccountUnconfirmed : ErrorReason()
    data object ChannelDisabled : ErrorReason()
    data object PrivacyAckRequired : ErrorReason()
    data object CrashReportsOff : ErrorReason()
    data object OwnerCannotBeDeactivated : ErrorReason()
    data object LastSuperAdmin : ErrorReason()
    data object TransferExpired : ErrorReason()
    data object OwnershipTransferPending : ErrorReason()
    data object TwoPersonPending : ErrorReason()
    data object RunnerUntested : ErrorReason()
    data object CheckRequired : ErrorReason()
    data object TestRequired : ErrorReason()
    data object ProviderNotImplemented : ErrorReason()
    data object WallOnHub : ErrorReason()

    // resource_exhausted
    data object RateLimit : ErrorReason()
    data object BudgetCap : ErrorReason()
    data object Quota : ErrorReason()
    data object DiskGuard : ErrorReason()
    data object MemoryGuard : ErrorReason()
    data object BodyTooLarge : ErrorReason()
    data object QueueFull : ErrorReason()

    // unavailable
    data object BackendDown : ErrorReason()
    data object HermesStarting : ErrorReason()
    data object FeishuUnreachable : ErrorReason()
    data object StoreBusy : ErrorReason()

    data object Internal : ErrorReason()
    data class Unknown(val value: String) : ErrorReason()

    val canonicalString: String
        get() = when (this) {
            TokenExpired -> "token_expired"
            DeviceRevoked -> "device_revoked"
            ReauthRequired -> "reauth_required"
            Role -> "role"
            PrivateThread -> "private_thread"
            RedLine -> "red_line"
            is Policy -> "policy:$name"
            NotProvisioned -> "not_provisioned"
            MemberDeactivated -> "member_deactivated"
            SuperAdminOnly -> "super_admin_only"
            OwnerOnly -> "owner_only"
            SelfConfirm -> "self_confirm"
            SelfGrant -> "self_grant"
            GrantNotAllowed -> "grant_not_allowed"
            DesktopRequired -> "desktop_required"
            ReleaseManagerRequired -> "release_manager_required"
            DevinfoPathNotAllowed -> "devinfo_path_not_allowed"
            is SettingInvalid -> "setting_invalid:$key"
            WindowInvalid -> "window_invalid"
            UrlInvalid -> "url_invalid"
            SecretRequired -> "secret_required"
            TemplateMissingProject -> "template_missing_project"
            ClientMsgId -> "client_msg_id"
            NodeNameTaken -> "node_name_taken"
            VersionConflict -> "version_conflict"
            ThreadBusyForSteer -> "thread_busy_for_steer"
            LockHeld -> "lock_held"
            StaleFencingToken -> "stale_fencing_token"
            UnrecordedCommit -> "unrecorded_commit"
            SecretDetected -> "secret_detected"
            ClientTooOld -> "client_too_old"
            HubRecovering -> "hub_recovering"
            SecretsLocked -> "secrets_locked"
            KillSwitch -> "kill_switch"
            TermsCheckMissing -> "terms_check_missing"
            ProfileLimit -> "profile_limit"
            ProfileExceedsHardware -> "profile_exceeds_hardware"
            NoHeavyBuilder -> "no_heavy_builder"
            HeavyWindow -> "heavy_window"
            NodeOffline -> "node_offline"
            DeveloperAccountUnconfirmed -> "developer_account_unconfirmed"
            ChannelDisabled -> "channel_disabled"
            PrivacyAckRequired -> "privacy_ack_required"
            CrashReportsOff -> "crash_reports_off"
            OwnerCannotBeDeactivated -> "owner_cannot_be_deactivated"
            LastSuperAdmin -> "last_super_admin"
            TransferExpired -> "transfer_expired"
            OwnershipTransferPending -> "ownership_transfer_pending"
            TwoPersonPending -> "two_person_pending"
            RunnerUntested -> "runner_untested"
            CheckRequired -> "check_required"
            TestRequired -> "test_required"
            ProviderNotImplemented -> "provider_not_implemented"
            WallOnHub -> "wall_on_hub"
            RateLimit -> "rate_limit"
            BudgetCap -> "budget_cap"
            Quota -> "quota"
            DiskGuard -> "disk_guard"
            MemoryGuard -> "memory_guard"
            BodyTooLarge -> "body_too_large"
            QueueFull -> "queue_full"
            BackendDown -> "backend_down"
            HermesStarting -> "hermes_starting"
            FeishuUnreachable -> "feishu_unreachable"
            StoreBusy -> "store_busy"
            Internal -> "internal"
            is Unknown -> value
        }

    override fun toString(): String = canonicalString

    companion object {
        val aliasToCanonical: Map<String, String> = mapOf(
            "privacy_notice_required" to "privacy_ack_required",
            "two_person_required" to "self_confirm",
            "self_approval" to "self_confirm",
            "transfer_pending" to "ownership_transfer_pending",
            "account_deactivated" to "member_deactivated",
            "check_not_passed" to "check_required",
            "last_check_failed" to "check_required",
            "provider_not_available" to "provider_not_implemented",
            "windows_provider_not_implemented" to "provider_not_implemented",
            "step_up_required" to "reauth_required",
            "setting_version_conflict" to "version_conflict",
            "failed_precondition/version_conflict" to "version_conflict",
            "not_release_manager" to "release_manager_required",
            "play_channel_disabled" to "channel_disabled",
        )

        fun canonicalize(raw: String): String {
            val lowered = raw.trim().lowercase()
            return aliasToCanonical[lowered] ?: lowered
        }

        fun parse(rawReason: String): ErrorReason {
            val canonical = canonicalize(rawReason)
            if (canonical.startsWith("policy:")) {
                return Policy(canonical.removePrefix("policy:"))
            }
            if (canonical.startsWith("setting_invalid:")) {
                return SettingInvalid(canonical.removePrefix("setting_invalid:"))
            }
            return when (canonical) {
                "token_expired" -> TokenExpired
                "device_revoked" -> DeviceRevoked
                "reauth_required" -> ReauthRequired
                "role" -> Role
                "private_thread" -> PrivateThread
                "red_line" -> RedLine
                "not_provisioned" -> NotProvisioned
                "member_deactivated" -> MemberDeactivated
                "super_admin_only" -> SuperAdminOnly
                "owner_only" -> OwnerOnly
                "self_confirm" -> SelfConfirm
                "self_grant" -> SelfGrant
                "grant_not_allowed" -> GrantNotAllowed
                "desktop_required" -> DesktopRequired
                "release_manager_required" -> ReleaseManagerRequired
                "devinfo_path_not_allowed" -> DevinfoPathNotAllowed
                "window_invalid" -> WindowInvalid
                "url_invalid" -> UrlInvalid
                "secret_required" -> SecretRequired
                "template_missing_project" -> TemplateMissingProject
                "client_msg_id" -> ClientMsgId
                "node_name_taken" -> NodeNameTaken
                "version_conflict" -> VersionConflict
                "thread_busy_for_steer" -> ThreadBusyForSteer
                "lock_held" -> LockHeld
                "stale_fencing_token" -> StaleFencingToken
                "unrecorded_commit" -> UnrecordedCommit
                "secret_detected" -> SecretDetected
                "client_too_old" -> ClientTooOld
                "hub_recovering" -> HubRecovering
                "secrets_locked" -> SecretsLocked
                "kill_switch" -> KillSwitch
                "terms_check_missing" -> TermsCheckMissing
                "profile_limit" -> ProfileLimit
                "profile_exceeds_hardware" -> ProfileExceedsHardware
                "no_heavy_builder" -> NoHeavyBuilder
                "heavy_window" -> HeavyWindow
                "node_offline" -> NodeOffline
                "developer_account_unconfirmed" -> DeveloperAccountUnconfirmed
                "channel_disabled" -> ChannelDisabled
                "privacy_ack_required" -> PrivacyAckRequired
                "crash_reports_off" -> CrashReportsOff
                "owner_cannot_be_deactivated" -> OwnerCannotBeDeactivated
                "last_super_admin" -> LastSuperAdmin
                "transfer_expired" -> TransferExpired
                "ownership_transfer_pending" -> OwnershipTransferPending
                "two_person_pending" -> TwoPersonPending
                "runner_untested" -> RunnerUntested
                "check_required" -> CheckRequired
                "test_required" -> TestRequired
                "provider_not_implemented" -> ProviderNotImplemented
                "wall_on_hub" -> WallOnHub
                "rate_limit" -> RateLimit
                "budget_cap" -> BudgetCap
                "quota" -> Quota
                "disk_guard" -> DiskGuard
                "memory_guard" -> MemoryGuard
                "body_too_large" -> BodyTooLarge
                "queue_full" -> QueueFull
                "backend_down" -> BackendDown
                "hermes_starting" -> HermesStarting
                "feishu_unreachable" -> FeishuUnreachable
                "store_busy" -> StoreBusy
                "internal" -> Internal
                else -> Unknown(canonical)
            }
        }
    }
}

enum class GuildErrorCode(val wireName: String) {
    CANCELED("canceled"),
    UNKNOWN("unknown"),
    INVALID_ARGUMENT("invalid_argument"),
    DEADLINE_EXCEEDED("deadline_exceeded"),
    NOT_FOUND("not_found"),
    ALREADY_EXISTS("already_exists"),
    PERMISSION_DENIED("permission_denied"),
    RESOURCE_EXHAUSTED("resource_exhausted"),
    FAILED_PRECONDITION("failed_precondition"),
    ABORTED("aborted"),
    OUT_OF_RANGE("out_of_range"),
    UNIMPLEMENTED("unimplemented"),
    INTERNAL("internal"),
    UNAVAILABLE("unavailable"),
    DATA_LOSS("data_loss"),
    UNAUTHENTICATED("unauthenticated");

    companion object {
        fun fromConnectCode(code: Code): GuildErrorCode = when (code) {
            Code.CANCELED -> CANCELED
            Code.UNKNOWN -> UNKNOWN
            Code.INVALID_ARGUMENT -> INVALID_ARGUMENT
            Code.DEADLINE_EXCEEDED -> DEADLINE_EXCEEDED
            Code.NOT_FOUND -> NOT_FOUND
            Code.ALREADY_EXISTS -> ALREADY_EXISTS
            Code.PERMISSION_DENIED -> PERMISSION_DENIED
            Code.RESOURCE_EXHAUSTED -> RESOURCE_EXHAUSTED
            Code.FAILED_PRECONDITION -> FAILED_PRECONDITION
            Code.ABORTED -> ABORTED
            Code.OUT_OF_RANGE -> OUT_OF_RANGE
            Code.UNIMPLEMENTED -> UNIMPLEMENTED
            Code.INTERNAL_ERROR -> INTERNAL
            Code.UNAVAILABLE -> UNAVAILABLE
            Code.DATA_LOSS -> DATA_LOSS
            Code.UNAUTHENTICATED -> UNAUTHENTICATED
        }

        fun fromWireName(name: String): GuildErrorCode =
            entries.firstOrNull { it.wireName == name.lowercase() } ?: UNKNOWN
    }
}

data class GuildFieldError(
    val field: String,
    val reason: String,
    val message: String,
)

/**
 * Structured Guild Hall RPC/stream error carrying `guildhall.v1.ErrorDetail` fields (Dev Plan §2.6).
 */
class GuildError(
    val code: GuildErrorCode,
    val reason: ErrorReason,
    val rawReason: String = reason.canonicalString,
    val detailMessage: String,
    val correlationId: String = "",
    val retryAfterMs: Long? = null,
    val fieldErrors: List<GuildFieldError> = emptyList(),
    val params: Map<String, String> = emptyMap(),
    val link: String = "",
    val updateUrl: String = "",
    cause: Throwable? = null,
) : Exception(
    buildString {
        append(detailMessage.ifEmpty { "${code.wireName}/${reason.canonicalString}" })
        if (correlationId.isNotEmpty()) append(" [$correlationId]")
    },
    cause,
) {
    companion object {
        fun fromConnectException(ex: ConnectException): GuildError {
            val code = GuildErrorCode.fromConnectCode(ex.code)
            val detail = unpackErrorDetail(ex)
            if (detail != null) {
                val raw = detail.reason
                val parsedReason = ErrorReason.parse(raw.ifEmpty { code.wireName })
                val normalizedCode =
                    if (parsedReason == ErrorReason.VersionConflict && code == GuildErrorCode.FAILED_PRECONDITION) {
                        GuildErrorCode.ABORTED
                    } else {
                        code
                    }
                return GuildError(
                    code = normalizedCode,
                    reason = parsedReason,
                    rawReason = raw,
                    detailMessage = detail.message.ifEmpty { ex.message.orEmpty() },
                    correlationId = detail.correlationId,
                    retryAfterMs = if (detail.hasRetryAfterMs()) detail.retryAfterMs else null,
                    fieldErrors = detail.fieldErrorsList.map {
                        GuildFieldError(field = it.field, reason = it.reason, message = it.message)
                    },
                    params = detail.paramsMap.toMap(),
                    link = detail.link,
                    updateUrl = detail.updateUrl,
                    cause = ex,
                )
            }
            val fallbackRaw = if (code == GuildErrorCode.INTERNAL) "internal" else code.wireName
            return GuildError(
                code = code,
                reason = ErrorReason.parse(fallbackRaw),
                rawReason = fallbackRaw,
                detailMessage = ex.message ?: code.wireName,
                cause = ex,
            )
        }

        private fun unpackErrorDetail(ex: ConnectException): ErrorDetail? {
            val unpacked = runCatching { ex.unpackedDetails(ErrorDetail::class) }.getOrNull()
            if (!unpacked.isNullOrEmpty()) return unpacked.first()
            for (d in ex.details) {
                if (d.type.endsWith("guildhall.v1.ErrorDetail") || d.type.endsWith("ErrorDetail")) {
                    val parsed = runCatching { ErrorDetail.parseFrom(d.payload.toByteArray()) }.getOrNull()
                    if (parsed != null) return parsed
                }
            }
            return null
        }

        fun fromStreamError(err: StreamError): GuildError {
            val code = GuildErrorCode.fromWireName(err.code)
            val raw = err.reason.ifEmpty { code.wireName }
            return GuildError(
                code = code,
                reason = ErrorReason.parse(raw),
                rawReason = raw,
                detailMessage = err.message,
            )
        }
    }
}
