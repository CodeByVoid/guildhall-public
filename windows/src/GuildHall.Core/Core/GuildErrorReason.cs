// Canonical wire error reasons and RPC exception model (contracts/errors.md, R1, ADR 0013).
// Every reason on the wire is lower_snake; aliases from older spec text normalize to canonical values.

using Google.Protobuf;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.Rpc;

namespace GuildHall.Core.Core;

/// <summary>Canonical lower_snake error reasons from contracts/errors.md (R1).</summary>
public static class GuildErrorReason
{
    // unauthenticated
    public const string TokenExpired = "token_expired";
    public const string DeviceRevoked = "device_revoked";
    public const string ReauthRequired = "reauth_required";

    // permission_denied
    public const string Role = "role";
    public const string PrivateThread = "private_thread";
    public const string RedLine = "red_line";
    public const string NotProvisioned = "not_provisioned";
    public const string MemberDeactivated = "member_deactivated";
    public const string SuperAdminOnly = "super_admin_only";
    public const string OwnerOnly = "owner_only";
    public const string SelfConfirm = "self_confirm";
    public const string SelfGrant = "self_grant";
    public const string GrantNotAllowed = "grant_not_allowed";
    public const string DesktopRequired = "desktop_required";
    public const string ReleaseManagerRequired = "release_manager_required";
    public const string DevinfoPathNotAllowed = "devinfo_path_not_allowed";

    // invalid_argument
    public const string WindowInvalid = "window_invalid";
    public const string UrlInvalid = "url_invalid";
    public const string SecretRequired = "secret_required";
    public const string TemplateMissingProject = "template_missing_project";

    // already_exists
    public const string ClientMsgId = "client_msg_id";
    public const string NodeNameTaken = "node_name_taken";

    // aborted
    public const string VersionConflict = "version_conflict";

    // failed_precondition
    public const string ThreadBusyForSteer = "thread_busy_for_steer";
    public const string LockHeld = "lock_held";
    public const string StaleFencingToken = "stale_fencing_token";
    public const string UnrecordedCommit = "unrecorded_commit";
    public const string SecretDetected = "secret_detected";
    public const string ClientTooOld = "client_too_old";
    public const string HubRecovering = "hub_recovering";
    public const string SecretsLocked = "secrets_locked";
    public const string KillSwitch = "kill_switch";
    public const string TermsCheckMissing = "terms_check_missing";
    public const string ProfileLimit = "profile_limit";
    public const string ProfileExceedsHardware = "profile_exceeds_hardware";
    public const string NoWindowsBuilder = "no_windows_builder";
    public const string NoTrustedWindowsSigner = "no_trusted_windows_signer";
    public const string NoWindowsSigningRoute = "no_windows_signing_route";
    public const string NoHeavyBuilder = "no_heavy_builder";
    public const string HeavyWindow = "heavy_window";
    public const string NodeOffline = "node_offline";
    public const string SigningNotAllowed = "signing_not_allowed";
    public const string SigningNotAllowedHere = "signing_not_allowed_here";
    public const string DevinfoPinUnverified = "devinfo_pin_unverified";
    public const string SignoffRequired = "signoff_required";
    public const string DeveloperAccountUnconfirmed = "developer_account_unconfirmed";
    public const string ChannelDisabled = "channel_disabled";
    public const string PrivacyAckRequired = "privacy_ack_required";
    public const string CrashReportsOff = "crash_reports_off";
    public const string OwnerCannotBeDeactivated = "owner_cannot_be_deactivated";
    public const string OwnerProtected = "owner_protected";
    public const string LastSuperAdmin = "last_super_admin";
    public const string TransferTargetInvalid = "transfer_target_invalid";
    public const string TransferExpired = "transfer_expired";
    public const string OwnershipTransferPending = "ownership_transfer_pending";
    public const string TwoPersonPending = "two_person_pending";
    public const string RunnerUntested = "runner_untested";
    public const string CheckRequired = "check_required";
    public const string CheckStale = "check_stale";
    public const string TestRequired = "test_required";
    public const string TestRunning = "test_running";
    public const string ProviderNotImplemented = "provider_not_implemented";
    public const string WallOnHub = "wall_on_hub";
    public const string NoHeavyJobs = "no_heavy_jobs";
    public const string WindowNotNeeded = "window_not_needed";
    public const string NoReleaseManager = "no_release_manager";

    // resource_exhausted
    public const string RateLimit = "rate_limit";
    public const string BudgetCap = "budget_cap";
    public const string Quota = "quota";
    public const string DiskGuard = "disk_guard";
    public const string MemoryGuard = "memory_guard";
    public const string BodyTooLarge = "body_too_large";
    public const string QueueFull = "queue_full";

    // unavailable
    public const string BackendDown = "backend_down";
    public const string HermesStarting = "hermes_starting";
    public const string FeishuUnreachable = "feishu_unreachable";
    public const string StoreBusy = "store_busy";

    private static readonly Dictionary<string, string> Aliases = new(StringComparer.OrdinalIgnoreCase)
    {
        ["privacy_notice_required"] = PrivacyAckRequired,
        ["two_person_required"] = SelfConfirm,
        ["self_approval"] = SelfConfirm,
        ["transfer_pending"] = OwnershipTransferPending,
        ["account_deactivated"] = MemberDeactivated,
        ["check_not_passed"] = CheckRequired,
        ["last_check_failed"] = CheckRequired,
        ["provider_not_available"] = ProviderNotImplemented,
        ["windows_provider_not_implemented"] = ProviderNotImplemented,
        ["step_up_required"] = ReauthRequired,
        ["setting_version_conflict"] = VersionConflict,
        ["failed_precondition/version_conflict"] = VersionConflict,
        ["not_release_manager"] = ReleaseManagerRequired,
        ["play_channel_disabled"] = ChannelDisabled,
    };

    /// <summary>
    /// Normalizes a wire error reason to canonical lower_snake form, mapping all 14 documented
    /// aliases from contracts/errors.md (ADR 0013). Parameterized prefixes (e.g. policy:foo,
    /// setting_invalid:bar) preserve their parameter segment.
    /// </summary>
    public static string Normalize(string? rawReason)
    {
        if (string.IsNullOrWhiteSpace(rawReason))
        {
            return string.Empty;
        }

        var trimmed = rawReason.Trim();
        if (Aliases.TryGetValue(trimmed, out var directAlias))
        {
            return directAlias;
        }

        var lower = trimmed.ToLowerInvariant();
        if (Aliases.TryGetValue(lower, out var lowerAlias))
        {
            return lowerAlias;
        }

        return lower;
    }

    /// <summary>Returns true when the canonical reason starts with a parameterized prefix such as <c>setting_invalid:</c>.</summary>
    public static bool HasPrefix(string? reason, string prefix)
    {
        var normalized = Normalize(reason);
        return normalized.StartsWith(prefix, StringComparison.Ordinal);
    }

    /// <summary>Maps a canonical error reason to a localization key in i18n/messages/{en,zh-Hans}.yaml.</summary>
    public static string ToLocalizationKey(string? reason) => Normalize(reason) switch
    {
        NotProvisioned => "signin.notProvisioned",
        MemberDeactivated => "signin.deactivated",
        TokenExpired or DeviceRevoked => "signin.sessionExpired",
        ClientTooOld => "error.clientTooOld",
        HubRecovering => "error.hubRecovering",
        KillSwitch => "error.killSwitch",
        VersionConflict => "error.versionConflict",
        SelfConfirm => "error.selfConfirm",
        LastSuperAdmin => "error.lastSuperAdmin",
        TransferExpired => "error.transferExpired",
        OwnerCannotBeDeactivated => "admin.members.ownerCannot",
        ProfileExceedsHardware => "hub.profile.exceedsHardware",
        ProviderNotImplemented => "signing.windows.notImplemented",
        WallOnHub => "wall.onHub.guidance",
        DesktopRequired => "admin.continueOnDesktop",
        _ => "error.generic",
    };
}

/// <summary>Structured Connect RPC error carrying canonical lower_snake reason and CurrentEntity conflict data.</summary>
public sealed class GuildRpcException : Exception
{
    public GuildRpcException(
        ConnectCode code,
        string message,
        ErrorDetail? detail = null,
        int httpStatus = 0,
        Exception? innerException = null)
        : base(message, innerException)
    {
        Code = code;
        Detail = detail;
        HttpStatus = httpStatus;
        RawReason = detail?.Reason ?? string.Empty;
        Reason = GuildErrorReason.Normalize(RawReason);
    }

    public ConnectCode Code { get; }
    public ErrorDetail? Detail { get; }
    public int HttpStatus { get; }
    public string RawReason { get; }
    public string Reason { get; }

    public string CorrelationId => Detail?.CorrelationId ?? string.Empty;
    public long? RetryAfterMs => Detail is { HasRetryAfterMs: true } ? Detail.RetryAfterMs : null;
    public string Link => Detail?.Link ?? string.Empty;
    public string UpdateUrl => Detail?.UpdateUrl ?? string.Empty;
    public string CurrentEntityType => Detail?.CurrentEntityType ?? string.Empty;
    public byte[] CurrentEntityBytes => Detail?.CurrentEntity is { Length: > 0 } bs ? bs.ToByteArray() : Array.Empty<byte>();
    public IReadOnlyList<FieldError> FieldErrors => Detail is not null ? Detail.FieldErrors : Array.Empty<FieldError>();
    public IReadOnlyDictionary<string, string> Params => Detail is not null ? Detail.Params : EmptyParams;

    public bool IsVersionConflict => Code == ConnectCode.Aborted || Reason == GuildErrorReason.VersionConflict;
    public bool IsTokenExpired => Code == ConnectCode.Unauthenticated && Reason == GuildErrorReason.TokenExpired;
    public bool IsDeviceRevoked => Code == ConnectCode.Unauthenticated && Reason == GuildErrorReason.DeviceRevoked;
    public bool IsPrivacyAckRequired => Reason == GuildErrorReason.PrivacyAckRequired;
    public bool IsCrashReportsOff => Reason == GuildErrorReason.CrashReportsOff;
    public string LocalizationKey => Code == ConnectCode.Internal ? "error.internal" : GuildErrorReason.ToLocalizationKey(Reason);

    private static readonly IReadOnlyDictionary<string, string> EmptyParams = new Dictionary<string, string>(StringComparer.Ordinal);

    /// <summary>
    /// Decodes <c>ErrorDetail.current_entity</c> (protobuf bytes attached on <c>aborted/version_conflict</c>)
    /// into the expected generated protobuf message type.
    /// </summary>
    public bool TryDecodeCurrentEntity<TMessage>(MessageParser<TMessage> parser, out TMessage? entity)
        where TMessage : class, IMessage<TMessage>
    {
        ArgumentNullException.ThrowIfNull(parser);
        if (Detail?.CurrentEntity is not { Length: > 0 } bytes)
        {
            entity = null;
            return false;
        }

        try
        {
            entity = parser.ParseFrom(bytes);
            return true;
        }
        catch (InvalidProtocolBufferException)
        {
            entity = null;
            return false;
        }
    }

    public static GuildRpcException FromConnectException(ConnectException ex)
    {
        ArgumentNullException.ThrowIfNull(ex);
        return new GuildRpcException(ex.Code, ex.Message, ex.Detail, ex.HttpStatus, ex);
    }
}
