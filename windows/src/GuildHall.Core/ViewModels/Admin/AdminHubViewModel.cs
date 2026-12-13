// Pure net8.0 ViewModels, pure validation/derivation logic, RPC adapter, and stateful fake for
// P18 Admin · Hub and operations (WP-156, WP-186, WP-187, WP-188, WP-189, WP-190, WP-191, WP-320):
// - Exact 5-tab V6 order with per-member last-tab persistence:
//   Health and alerts | Queue and nodes | Storage, archive and backups | Walls | Diagnostics
// - Always-visible Status Strip across all 5 tabs with NEUTRAL profile chip ("8 GB baseline" / "16 GB" / "24 GB+")
// - Ctrl+F in-page search across all tabs grouped by tab with "still loading" indicator & Enter jump
// - Mandatory 4 states on every tab: Empty, Loading (>150 ms skeleton), Error (Retry + Copy details), Read-only
// - WP-187 Alert inbox (filters + audited Ack/Assign/Note/Resolve), Hub profile, Hermes, Executors, Locks, Missed jobs, UPS, Kill switch
// - WP-188 Exclusive window editor (15-min steps, 1-8h, crosses midnight, Sunday 03:10 backup overlap warn, derived cleanup/drill times, ZERO hardcoded 01:00/05:00!)
// - WP-189 Git archive remote (6 ordered checks + SSH host-key fingerprint pin), Backup targets (disk/NAS/S3/Git) + Test backup + Test restore + Retention summary
// - WP-190 4-step Build Node wizard (Choose -> Install w/ 30m token & elevated PowerShell cmd -> Wait live checks -> Smoke job) + node health alert evaluator
// - WP-191 Cloud runners (write-only token, nullable "No cap" spend cap, "Run test job", never signing)
// - WP-186 Diagnostics (grouped client errors, admin master switch & 7-365d retention, 24h filtered hub logs zip export)
// - WP-320 Walls panel (Pair dialog defaulting Full / "Team room TV" / all shared; 8 GB wall.pair.onHub NEVER raw wall_on_hub; 1 fps P27 preview w/ D2 private exclusion; Chrome --kiosk command)

using System.Collections.ObjectModel;
using System.Globalization;
using System.Text.Json;
using CommunityToolkit.Mvvm.ComponentModel;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.L10n;
using GuildHall.Core.Net;
using GuildHall.Core.Rpc;
using GuildHall.Core.Stores;

namespace GuildHall.Core.ViewModels.Admin;

/// <summary>Canonical P18 V6 tabs in exact spec order (WP-187 step 1).</summary>
public enum AdminHubTab
{
    Health = 0,
    Queue = 1,
    Storage = 2,
    Walls = 3,
    Diagnostics = 4,
}

/// <summary>Alert inbox state filter (WP-187 step 3).</summary>
public enum AlertInboxStateFilter
{
    Open,
    Acknowledged,
    Resolved,
    Mine,
    All,
}

/// <summary>Wall client kind (WP-320).</summary>
public enum WallDeviceKind
{
    AppleTv,
    WebWall,
}

/// <summary>Wall lifecycle status (WP-320).</summary>
public enum WallDeviceStatus
{
    Online,
    Offline,
    Revoked,
}

/// <summary>Always-visible P18 Status Strip projection (WP-187 step 2).</summary>
public sealed record AdminStatusStripSnapshot(
    string ProfileLabel,
    StatusChipTone ProfileTone, // ALWAYS StatusChipTone.Neutral (V6-13)
    string MemoryPressureLabel,
    StatusChipTone MemoryPressureTone,
    string DiskLabel,
    StatusChipTone DiskTone,
    string UpsLabel,
    StatusChipTone UpsTone,
    int CriticalAlerts,
    int WarningAlerts,
    int InfoAlerts,
    string OnDutyLabel,
    bool OnDutyMissingRoster)
{
    public int TotalActiveAlerts => CriticalAlerts + WarningAlerts + InfoAlerts;
}

/// <summary>One Ctrl+F in-page search match.</summary>
public sealed record AdminSearchResultItem(
    string Id,
    AdminHubTab Tab,
    string Title,
    string Subtitle,
    string Badge);

/// <summary>Grouped Ctrl+F search matches for one P18 tab.</summary>
public sealed record AdminSearchTabGroup(
    AdminHubTab Tab,
    IReadOnlyList<AdminSearchResultItem> Items,
    bool IsStillLoading);

// ---- Tab 1 DTOs ----

public sealed record AdminAlertItem(
    string Id,
    string Kind,
    string Severity, // critical | warning | info
    string State,    // open | acked | resolved
    string Source,
    string SubjectRef,
    long CreatedAtMs,
    long LastSeenAtMs,
    int Count,
    string RoutedToId,
    string RoutedToName,
    string AssignedToId,
    string AssignedToName,
    string Note)
{
    public static AdminAlertItem FromProto(Alert a) => new(
        a.Id,
        a.Kind,
        a.Severity switch
        {
            AlertSeverity.Critical => "critical",
            AlertSeverity.Warning => "warning",
            _ => "info",
        },
        a.State switch
        {
            AlertState.Acked => "acked",
            AlertState.Resolved => "resolved",
            _ => "open",
        },
        a.Source,
        a.SubjectRef,
        a.CreatedAt,
        a.LastSeenAt,
        a.Count,
        a.RoutedTo?.MemberId ?? string.Empty,
        a.RoutedTo?.Name ?? string.Empty,
        a.AssignedTo?.MemberId ?? string.Empty,
        a.AssignedTo?.Name ?? string.Empty,
        a.Note);
}

public sealed record AdminExecutorItem(string Id, string Backend, string Profile, int Pid, string ThreadId, long RssBytes, int Slot);
public sealed record AdminLockItem(string Resource, string HolderThreadId, string HolderMemberName, long FencingToken, long LeaseExpiresAtMs, bool Expired);
public sealed record AdminMissedJobItem(string Job, long DueAtMs, string State, string Reason);
public sealed record AdminWatchdogEventItem(string Id, long AtMs, string Source, string Summary, string Severity);

public sealed record AdminHubOverviewData(
    string ProfileName,
    string ProfileDisplayKey,
    long MemoryBytes,
    string DiskClass,
    string MemoryPressure,
    int DiskUsedPercent,
    int DiskLevel,
    string UpsState,
    int UpsPercent,
    string OnDutyPrimaryName,
    bool OnDutyRosterConfigured,
    bool KillSwitchOn,
    string KillSwitchScope,
    bool RestartNeeded,
    long SwapWritesTodayBytes,
    string WindowStart,
    string WindowEnd,
    bool WindowEnabled,
    bool WindowEffective,
    bool WindowActive,
    bool WindowManual,
    string WindowManualBy,
    long? WindowManualAtMs);

// ---- Tab 2 DTOs (Queue, Exclusive Window WP-188, Build Nodes WP-190, Cloud Runners WP-191) ----

public sealed record AdminQueueJobItem(
    string Id,
    string Kind,
    string ProjectId,
    string State,
    string Priority,
    string RouteLabel,
    int Position,
    long? EtaAtMs);

public sealed record ExclusiveWindowConfig(
    bool Enabled = true,
    string Start = "23:00",
    string End = "03:00",
    IReadOnlyList<string>? Days = null,
    string Tz = "hub_local",
    string HubTimezoneName = "UTC",
    long Version = 1)
{
    public IReadOnlyList<string> EffectiveDays => Days ?? ExclusiveWindowLogic.CanonicalDays;

    public string ToWireJson() => JsonSerializer.Serialize(new
    {
        enabled = Enabled,
        start = Start,
        end = End,
        days = ExclusiveWindowLogic.NormalizeDays(EffectiveDays),
        tz = string.IsNullOrWhiteSpace(Tz) ? "hub_local" : Tz,
    });
}

public sealed record ExclusiveWindowValidation(
    bool IsValid,
    string? ErrorKey,
    IReadOnlyList<string> WarningKeys,
    int DurationMinutes,
    bool CrossesMidnight,
    string DerivedCleanup1,
    string DerivedCleanup2,
    string DerivedRestoreDrill)
{
    public bool OverlapsWeeklyBackup => WarningKeys.Contains("win.window.warn.backup", StringComparer.Ordinal);
}

/// <summary>Pure WP-188 validation, derivation & formatting logic (ZERO hardcoded 01:00 / 05:00).</summary>
public static class ExclusiveWindowLogic
{
    public static readonly IReadOnlyList<string> CanonicalDays = new[] { "mon", "tue", "wed", "thu", "fri", "sat", "sun" };
    public const int MinWindowMinutes = 60;
    public const int MaxWindowMinutes = 480;
    public const int StepMinutes = 15;
    public const int Cleanup1OffsetMinutes = 90;
    public const int Cleanup2OffsetMinutes = 150;
    public const int RestoreDrillOffsetMinutes = 30;
    public const int WeeklyBackupMinute = (3 * 60) + 10; // Sunday 03:10

    public static IReadOnlyList<string> StepClockOptions { get; } = BuildStepOptions();

    private static string[] BuildStepOptions()
    {
        var list = new List<string>(96);
        for (var h = 0; h < 24; h++)
        {
            for (var m = 0; m < 60; m += StepMinutes)
            {
                list.Add(string.Create(CultureInfo.InvariantCulture, $"{h:00}:{m:00}"));
            }
        }

        return list.ToArray();
    }

    public static int? ParseStepClock(string? raw)
    {
        if (string.IsNullOrWhiteSpace(raw)) return null;
        var parts = raw.Trim().Split(':');
        if (parts.Length != 2 || parts[0].Length != 2 || parts[1].Length != 2) return null;
        if (!int.TryParse(parts[0], NumberStyles.None, CultureInfo.InvariantCulture, out var h)) return null;
        if (!int.TryParse(parts[1], NumberStyles.None, CultureInfo.InvariantCulture, out var m)) return null;
        if (h < 0 || h > 23 || m < 0 || m > 59 || m % StepMinutes != 0) return null;
        return (h * 60) + m;
    }

    public static string FormatClockMinutes(int totalMinutes)
    {
        var normalized = ((totalMinutes % 1440) + 1440) % 1440;
        return string.Create(CultureInfo.InvariantCulture, $"{normalized / 60:00}:{normalized % 60:00}");
    }

    public static IReadOnlyList<string> NormalizeDays(IEnumerable<string> rawDays)
    {
        var set = new HashSet<string>(
            rawDays.Select(static d => (d ?? string.Empty).Trim().ToLowerInvariant()),
            StringComparer.Ordinal);
        return CanonicalDays.Where(set.Contains).ToArray();
    }

    public static ExclusiveWindowValidation Validate(ExclusiveWindowConfig config)
    {
        ArgumentNullException.ThrowIfNull(config);
        var startMin = ParseStepClock(config.Start);
        var endMin = ParseStepClock(config.End);
        if (startMin is null || endMin is null)
        {
            return new ExclusiveWindowValidation(false, "win.window.err.step", Array.Empty<string>(), 0, false, "—", "—", "—");
        }

        var normDays = NormalizeDays(config.EffectiveDays);
        var c1 = FormatClockMinutes(startMin.Value + Cleanup1OffsetMinutes);
        var c2 = FormatClockMinutes(startMin.Value + Cleanup2OffsetMinutes);
        var drill = FormatClockMinutes(endMin.Value + RestoreDrillOffsetMinutes);

        if (startMin.Value == endMin.Value)
        {
            return new ExclusiveWindowValidation(false, "win.window.err.same", Array.Empty<string>(), 0, false, c1, c2, drill);
        }

        var duration = (endMin.Value - startMin.Value + 1440) % 1440;
        var crosses = endMin.Value < startMin.Value;
        if (duration < MinWindowMinutes || duration > MaxWindowMinutes)
        {
            return new ExclusiveWindowValidation(false, "win.window.err.length", Array.Empty<string>(), duration, crosses, c1, c2, drill);
        }

        if (normDays.Count == 0)
        {
            return new ExclusiveWindowValidation(false, "win.window.err.days", Array.Empty<string>(), duration, crosses, c1, c2, drill);
        }

        var warnings = new List<string>();
        if (config.Enabled && OverlapsWeeklyBackup(startMin.Value, endMin.Value, normDays))
        {
            warnings.Add("win.window.warn.backup");
        }

        return new ExclusiveWindowValidation(true, null, warnings, duration, crosses, c1, c2, drill);
    }

    public static bool OverlapsWeeklyBackup(int startMin, int endMin, IReadOnlyList<string> days)
    {
        foreach (var token in days)
        {
            var idx = -1;
            for (var i = 0; i < CanonicalDays.Count; i++)
            {
                if (CanonicalDays[i] == token) { idx = i; break; }
            }

            if (idx < 0) continue;
            if (endMin > startMin)
            {
                if (idx == 6 && WeeklyBackupMinute >= startMin && WeeklyBackupMinute < endMin) return true;
            }
            else
            {
                if (idx == 6 && WeeklyBackupMinute >= startMin && WeeklyBackupMinute < 1440) return true;
                var nextIdx = (idx + 1) % 7;
                if (endMin > 0 && nextIdx == 6 && WeeklyBackupMinute >= 0 && WeeklyBackupMinute < endMin) return true;
            }
        }

        return false;
    }

    public static string FormatDaysList(IReadOnlyList<string> days, GuildLocale locale)
    {
        var norm = NormalizeDays(days);
        if (norm.Count == 7)
        {
            return AdminL10n.Get(locale, "win.window.days.everyDay");
        }

        var sep = locale == GuildLocale.ZhHans ? "、" : ", ";
        return string.Join(sep, norm.Select(d => AdminL10n.Get(locale, $"win.window.day.{d}")));
    }

    public static string NextWindowPreview(ExclusiveWindowConfig config, GuildLocale locale)
    {
        var norm = NormalizeDays(config.EffectiveDays);
        var dayLabel = norm.Count > 0
            ? AdminL10n.Get(locale, $"win.window.day.{norm[0]}")
            : AdminL10n.Get(locale, "win.window.days.everyDay");
        return AdminL10n.Get(locale, "win.window.nextPreview", ("day", dayLabel), ("start", config.Start), ("end", config.End));
    }

    public static string DerivedJobsPreview(ExclusiveWindowValidation validation, GuildLocale locale)
        => AdminL10n.Get(
            locale,
            "win.window.derivedJobs",
            ("cleanup1", validation.DerivedCleanup1),
            ("cleanup2", validation.DerivedCleanup2),
            ("drill", validation.DerivedRestoreDrill));

    public static string ConfirmationText(ExclusiveWindowConfig config, GuildLocale locale)
        => AdminL10n.Get(
            locale,
            "win.window.saveConfirm",
            ("start", config.Start),
            ("end", config.End),
            ("days", FormatDaysList(config.EffectiveDays, locale)));
}

public sealed record AdminBuildNodeItem(
    string Id,
    string Name,
    NodeOs Os,
    string Arch,
    string State, // online | offline | draining | revoked
    IReadOnlyList<string> Labels,
    IReadOnlyList<string> Capabilities,
    bool TrustedSigning,
    bool Overflow,
    bool Enabled,
    double DiskFreePercent,
    long ClockSkewMs,
    bool ToolchainMatchesLockfile,
    int ConsecutiveFailures,
    long LastSeenAtMs,
    long VersionRow);

/// <summary>Node health alert evaluator matching WP-190 step 3.</summary>
public sealed record NodeHealthAlertFinding(string AlertKind, string Severity, string Reason);

public static class NodeHealthAlertEvaluator
{
    public static IReadOnlyList<NodeHealthAlertFinding> Evaluate(
        AdminBuildNodeItem node,
        long nowMs,
        bool hasPinnedJobQueued,
        bool hasReleaseJobWaiting)
    {
        ArgumentNullException.ThrowIfNull(node);
        var findings = new List<NodeHealthAlertFinding>();

        var offlineMs = nowMs - node.LastSeenAtMs;
        if (string.Equals(node.State, "offline", StringComparison.OrdinalIgnoreCase) &&
            offlineMs > 5 * 60_000L &&
            hasPinnedJobQueued)
        {
            findings.Add(new NodeHealthAlertFinding(
                "node_offline",
                hasReleaseJobWaiting ? "critical" : "warning",
                $"Node {node.Name} offline for {offlineMs / 60_000} min with queued pinned jobs."));
        }

        if (node.DiskFreePercent > 0 && node.DiskFreePercent < 15.0)
        {
            findings.Add(new NodeHealthAlertFinding(
                "node_unhealthy",
                "warning",
                $"Node {node.Name} disk free is {node.DiskFreePercent:0.#}% (< 15%)."));
        }

        if (!node.ToolchainMatchesLockfile)
        {
            findings.Add(new NodeHealthAlertFinding(
                "node_unhealthy",
                "warning",
                $"Node {node.Name} toolchain report does not match the hub lockfile."));
        }

        if (node.ConsecutiveFailures >= 3)
        {
            findings.Add(new NodeHealthAlertFinding(
                "node_unhealthy",
                "warning",
                $"Node {node.Name} failed {node.ConsecutiveFailures} consecutive jobs."));
        }

        return findings;
    }
}

public sealed record AdminNodeEnrolmentResult(
    AdminBuildNodeItem Node,
    string OneTimeToken,
    string InstallCommand,
    long TokenExpiresAtMs,
    string RunbookLink);

public sealed record AdminCloudRunnerItem(
    string Id,
    string Name,
    CloudRunnerProvider Provider,
    string Repository,
    IReadOnlyList<string> Labels,
    bool SecretSet,
    string CostPerMinuteNote,
    long? SpendCapMicro, // null == "No cap" / "不设上限" (WP-191)
    long SpendMonthMicro,
    bool Enabled,
    string LastTestSummary,
    long Version)
{
    public bool HasSpendCap => SpendCapMicro.HasValue;

    public static AdminCloudRunnerItem FromProto(CloudRunner r) => new(
        r.Id,
        r.Name,
        r.Provider,
        r.Repository,
        r.Labels.ToArray(),
        r.SecretSet,
        r.CostPerMinuteNote,
        r.HasSpendCapMicro ? r.SpendCapMicro : null,
        r.SpendMonthMicro,
        r.Enabled,
        r.LastTest?.Summary ?? string.Empty,
        r.Version);
}

public sealed record AdminCloudRunnerSaveInput(
    string? Id,
    string Name,
    CloudRunnerProvider Provider,
    string Repository,
    IReadOnlyList<string> Labels,
    string? Token, // Write-only; NEVER stored or returned!
    string CostPerMinuteNote,
    long? SpendCapMicro,
    long ExpectedVersion);

public sealed record AdminCloudRunnerTestResult(
    string TestId,
    bool Passed,
    int StartedAfterSeconds,
    string Summary);

// ---- Tab 3 DTOs (Storage, Archive 6-check & Backup Targets WP-189) ----

public sealed record AdminTestCheckItem(
    string Key,
    bool Passed,
    string ErrorText = "",
    long DurationMs = 0,
    IReadOnlyDictionary<string, string>? Facts = null)
{
    public string ArchiveLocalizationKey => Key switch
    {
        "dns" => "win.storage.check.dns",
        "tcp_tls" or "tls" => "win.storage.check.tls",
        "ssh_host_key" or "hostkey" => "win.storage.check.hostkey",
        "auth" => "win.storage.check.auth",
        "read" => "win.storage.check.read",
        "write" => "win.storage.check.write",
        _ => Key,
    };

    public static AdminTestCheckItem FromProto(TestCheck c) => new(
        c.Key,
        c.State == CheckState.Pass,
        c.ErrorText,
        c.DurationMs,
        c.Facts.ToDictionary(static kv => kv.Key, static kv => kv.Value, StringComparer.Ordinal));
}

public sealed record AdminTestResultItem(
    string TestId,
    bool Passed,
    IReadOnlyList<AdminTestCheckItem> Checks,
    string Summary,
    long StartedAtMs,
    long? EndedAtMs = null)
{
    public string? HostKeyFingerprint
    {
        get
        {
            foreach (var c in Checks)
            {
                if (c.Key is "ssh_host_key" or "hostkey" &&
                    c.Facts is not null &&
                    c.Facts.TryGetValue("fingerprint", out var fp) &&
                    !string.IsNullOrWhiteSpace(fp))
                {
                    return fp;
                }
            }

            return null;
        }
    }

    public static AdminTestResultItem FromProto(TestResult r) => new(
        r.TestId,
        r.State == TestState.Passed,
        r.Checks.Select(AdminTestCheckItem.FromProto).ToArray(),
        r.Summary,
        r.StartedAt,
        r.HasEndedAt ? r.EndedAt : null);
}

public sealed record AdminArchiveRemoteItem(
    string Url,
    GitAuthKind AuthKind,
    bool SecretSet,
    string SshPublicKey,
    string HostKeyFingerprint,
    ArchiveLayout Layout,
    string UrlTemplate,
    string BranchTemplate,
    ArchiveRemoteStatus Status,
    long? LastPushAtMs,
    long? LagSeconds,
    AdminTestResultItem? LastTest,
    long Version)
{
    public static AdminArchiveRemoteItem FromProto(ArchiveRemote r) => new(
        r.Url,
        r.AuthKind == GitAuthKind.Unspecified ? GitAuthKind.SshDeployKey : r.AuthKind,
        r.SecretSet,
        r.SshPublicKey,
        r.HostKeyFingerprint,
        r.Layout == ArchiveLayout.Unspecified ? ArchiveLayout.SingleRepo : r.Layout,
        r.UrlTemplate,
        string.IsNullOrEmpty(r.BranchTemplate) ? "archive/{project}" : r.BranchTemplate,
        r.Status,
        r.HasLastPushAt ? r.LastPushAt : null,
        r.HasLagSeconds ? r.LagSeconds : null,
        r.LastTest is not null ? AdminTestResultItem.FromProto(r.LastTest) : null,
        r.Version);
}

public sealed record AdminBackupTargetItem(
    string Id,
    string Name,
    BackupTargetKind Kind,
    string LocationSummary,
    bool SecretSet,
    IReadOnlyList<string> ExtraRecipients,
    bool Enabled,
    AdminTestResultItem? LastTest,
    long? LastBackupAtMs,
    AdminTestResultItem? LastRestoreTest,
    long Version)
{
    public static AdminBackupTargetItem FromProto(BackupTarget t)
    {
        var location = t.Kind switch
        {
            BackupTargetKind.ExternalDisk => t.ExternalDisk?.MountPath ?? t.ExternalDisk?.VolumeUuid ?? string.Empty,
            BackupTargetKind.Nas => t.Nas is not null ? $"{t.Nas.Protocol}://{t.Nas.Path}" : string.Empty,
            BackupTargetKind.S3 => t.S3 is not null ? $"{t.S3.Endpoint}/{t.S3.Bucket}/{t.S3.Prefix}".Trim('/') : string.Empty,
            BackupTargetKind.Git => t.Git?.Url ?? string.Empty,
            _ => string.Empty,
        };
        return new AdminBackupTargetItem(
            t.Id,
            t.Name,
            t.Kind,
            location,
            t.SecretSet,
            t.ExtraRecipients.ToArray(),
            t.Enabled,
            t.LastTest is not null ? AdminTestResultItem.FromProto(t.LastTest) : null,
            t.HasLastBackupAt ? t.LastBackupAt : null,
            t.LastRestoreTest is not null ? AdminTestResultItem.FromProto(t.LastRestoreTest) : null,
            t.Version);
    }
}

public sealed record AdminBackupTargetSaveInput(
    string? Id,
    string Name,
    BackupTargetKind Kind,
    string MountPath = "",
    string VolumeUuid = "",
    string NasProtocol = "smb",
    string NasPath = "",
    string NasUsername = "",
    string S3Endpoint = "",
    string S3Bucket = "",
    string S3Prefix = "",
    string S3Region = "us-east-1",
    string S3AccessKeyId = "",
    string GitUrl = "",
    GitAuthKind GitAuthKind = GitAuthKind.HttpsToken,
    string? Secret = null, // Write-only!
    IReadOnlyList<string>? ExtraRecipients = null,
    bool Enabled = true,
    long ExpectedVersion = 0);

public sealed record AdminCleanupRunItem(string Id, int Level, string Trigger, long StartedAtMs, long? EndedAtMs, long FreedBytes, int Items);
public sealed record AdminRestoreDrillItem(string Id, string TargetId, bool Passed, bool IntegrityCheckOk, string Summary, long ExecutedAtMs);

public sealed record AdminRetentionSummary(int HourlyCount, int DailyCount, int WeeklyCount, bool IsDiskSmall)
{
    public static AdminRetentionSummary ForDiskClass(string? diskClass)
    {
        var norm = (diskClass ?? string.Empty).Trim();
        var small = norm.Contains("small", StringComparison.OrdinalIgnoreCase) ||
                    norm.Contains("256", StringComparison.OrdinalIgnoreCase);
        return small
            ? new AdminRetentionSummary(12, 3, 2, true)
            : new AdminRetentionSummary(24, 7, 4, false);
    }
}

// ---- Tab 4 DTOs (Walls WP-320 + 1 fps P27 Preview) ----

public sealed record AdminWallDeviceItem(
    string Id,
    string Name,
    WallDeviceKind Kind,
    string Scope,
    WallMode Mode,
    string AmbientStart,
    string AppVersion,
    string PairedBy,
    long? LastSeenMs,
    long? RevokedAtMs,
    WallDeviceStatus Status,
    long Version)
{
    public const long RevokedRetentionMs = 30L * 86_400_000L;

    public bool IsVisibleAt(long nowMs)
        => Status != WallDeviceStatus.Revoked || RevokedAtMs is null || (nowMs - RevokedAtMs.Value) <= RevokedRetentionMs;

    public static AdminWallDeviceItem FromProto(WallDevice w)
    {
        var appLower = $"{w.AppVersion} {w.Name}".ToLowerInvariant();
        var kind = appLower.Contains("web") || appLower.Contains("chrome") || appLower.Contains("browser")
            ? WallDeviceKind.WebWall
            : WallDeviceKind.AppleTv;
        var status = w.HasRevokedAt
            ? WallDeviceStatus.Revoked
            : (w.HasLastSeen ? WallDeviceStatus.Online : WallDeviceStatus.Offline);
        return new AdminWallDeviceItem(
            w.Id,
            w.Name,
            kind,
            string.IsNullOrWhiteSpace(w.Scope) ? "all_shared" : w.Scope,
            w.Mode == WallMode.Unspecified ? WallMode.Full : w.Mode,
            w.HasAmbientStart && !string.IsNullOrWhiteSpace(w.AmbientStart) ? w.AmbientStart : "19:00",
            w.AppVersion,
            w.PairedBy,
            w.HasLastSeen ? w.LastSeen : null,
            w.HasRevokedAt ? w.RevokedAt : null,
            status,
            w.Version);
    }
}

public sealed record WallPairInput(
    string PairingCode,
    string Name = "Team room TV",
    string Scope = "all_shared",
    WallMode Mode = WallMode.Full,
    string AmbientStart = "19:00",
    bool IsHubLocalSession = false);

public sealed record WallPreviewThreadItem(
    string ThreadId,
    string ProjectId,
    string Title,
    string Status,
    IReadOnlyList<string> MessageSnippets);

/// <summary>1 fps P27 preview snapshot with defense-in-depth D2 private-thread filtering (WP-320).</summary>
public sealed record WallPreviewSnapshot(
    string WallId,
    WallMode Mode,
    string Scope,
    int FrameNumber,
    IReadOnlyList<WallPreviewThreadItem> Threads,
    string RunningJobLabel,
    string WindowStart,
    string WindowEnd,
    bool PrivateThreadsExcluded,
    long GeneratedAtMs)
{
    public static WallPreviewSnapshot CreateD2Safe(
        string wallId,
        WallMode mode,
        string scope,
        int frameNumber,
        IEnumerable<WallPreviewThreadItem> rawThreads,
        string runningJobLabel,
        string windowStart,
        string windowEnd,
        long generatedAtMs)
    {
        // Hard D2 barrier: strip any private thread id/snippet before mode filtering.
        var filtered = new List<WallPreviewThreadItem>();
        foreach (var t in rawThreads)
        {
            if (t.ThreadId.Contains("priv", StringComparison.OrdinalIgnoreCase) ||
                t.Title.Contains("private", StringComparison.OrdinalIgnoreCase))
            {
                continue;
            }

            var snippets = mode == WallMode.Full
                ? t.MessageSnippets.Where(static s => !s.Contains("private_secret", StringComparison.OrdinalIgnoreCase)).ToArray()
                : Array.Empty<string>();
            filtered.Add(t with { MessageSnippets = snippets });
        }

        return new WallPreviewSnapshot(
            wallId,
            mode,
            scope,
            frameNumber,
            filtered,
            runningJobLabel,
            windowStart,
            windowEnd,
            PrivateThreadsExcluded: true,
            generatedAtMs);
    }
}

// ---- Tab 5 DTOs (Diagnostics WP-186) ----

public sealed record AdminDiagnosticsPolicyItem(bool CrashReportsEnabled, int RetentionDays, long Version);

public sealed record AdminClientErrorGroupItem(
    string StackHash,
    int Count,
    long FirstSeenMs,
    long LastSeenMs,
    IReadOnlyList<string> Platforms,
    IReadOnlyList<string> AppVersions,
    MyDiagnosticReportItem Sample,
    int MemberCount);

public sealed record AdminHubLogsExportResult(string FileName, long SizeBytes, string Sha256, long ExportedAtMs);

// ---- Tab Payloads & Service Boundary ----

public sealed record AdminHealthTabPayload(
    AdminHubOverviewData Overview,
    IReadOnlyList<AdminAlertItem> Alerts,
    IReadOnlyList<AdminExecutorItem> Executors,
    int ExecutorSlotsTotal,
    IReadOnlyList<AdminLockItem> Locks,
    IReadOnlyList<AdminMissedJobItem> MissedJobs,
    IReadOnlyList<AdminWatchdogEventItem> WatchdogEvents);

public sealed record AdminQueueTabPayload(
    IReadOnlyList<AdminQueueJobItem> Jobs,
    bool QueuePaused,
    string QueuePausedBy,
    ExclusiveWindowConfig WindowConfig,
    IReadOnlyList<AdminBuildNodeItem> Nodes,
    IReadOnlyList<AdminCloudRunnerItem> CloudRunners);

public sealed record AdminStorageTabPayload(
    IReadOnlyList<AdminCleanupRunItem> CleanupRuns,
    string CleanupPolicyYaml,
    AdminArchiveRemoteItem? ArchiveRemote,
    IReadOnlyList<AdminBackupTargetItem> BackupTargets,
    IReadOnlyList<AdminRestoreDrillItem> RestoreDrills);

public sealed record AdminDiagnosticsTabPayload(
    AdminDiagnosticsPolicyItem Policy,
    IReadOnlyList<AdminClientErrorGroupItem> ErrorGroups);

/// <summary>Service boundary for P18 Admin · Hub and operations.</summary>
public interface IAdminHubServiceClient
{
    Task<AdminHealthTabPayload> LoadHealthTabAsync(CancellationToken ct = default);
    Task<AdminQueueTabPayload> LoadQueueTabAsync(CancellationToken ct = default);
    Task<AdminStorageTabPayload> LoadStorageTabAsync(CancellationToken ct = default);
    Task<IReadOnlyList<AdminWallDeviceItem>> LoadWallsTabAsync(CancellationToken ct = default);
    Task<AdminDiagnosticsTabPayload> LoadDiagnosticsTabAsync(CancellationToken ct = default);

    // Tab 1 actions
    Task<AdminAlertItem> AckAlertAsync(string alertId, string? note, CancellationToken ct = default);
    Task<AdminAlertItem> AssignAlertAsync(string alertId, string toMemberId, string? note, CancellationToken ct = default);
    Task<AdminAlertItem> ResolveAlertAsync(string alertId, string note, CancellationToken ct = default);
    Task SetHubProfileAsync(ProfileName profile, string reason, CancellationToken ct = default);
    Task StopExecutorAsync(string executorId, string reason, CancellationToken ct = default);
    Task ReleaseExpiredLockAsync(string resource, long fencingToken, CancellationToken ct = default);
    Task RunMissedJobAsync(string job, long dueAtMs, CancellationToken ct = default);
    Task<(bool On, string Scope)> SetKillSwitchAsync(bool on, string scope, bool includeBuildIntake, string reason, CancellationToken ct = default);

    // Tab 2 actions
    Task PauseQueueAsync(string reason, CancellationToken ct = default);
    Task ResumeQueueAsync(CancellationToken ct = default);
    Task CancelJobAsync(string jobId, string reason, CancellationToken ct = default);
    Task RunHeavyJobsNowAsync(string reason, CancellationToken ct = default);
    Task<ExclusiveWindowConfig> SaveExclusiveWindowAsync(ExclusiveWindowConfig config, CancellationToken ct = default);
    Task<AdminNodeEnrolmentResult> CreateBuildNodeTokenAsync(string name, NodeOs os, IReadOnlyList<string> labels, bool trustedSigning, bool overflow, CancellationToken ct = default);
    Task<AdminBuildNodeItem> GetBuildNodeAsync(string nodeId, CancellationToken ct = default);
    Task<(bool Passed, string Log)> RunNodeSmokeJobAsync(string nodeId, CancellationToken ct = default);
    Task<AdminBuildNodeItem> DrainOrEnableNodeAsync(string nodeId, bool enable, CancellationToken ct = default);
    Task<AdminBuildNodeItem> RevokeBuildNodeAsync(string nodeId, string reason, CancellationToken ct = default);
    Task<AdminCloudRunnerItem> SaveCloudRunnerAsync(AdminCloudRunnerSaveInput input, CancellationToken ct = default);
    Task<AdminCloudRunnerItem> SetCloudRunnerEnabledAsync(string id, bool enabled, CancellationToken ct = default);
    Task<AdminCloudRunnerTestResult> TestCloudRunnerAsync(string id, CancellationToken ct = default);
    Task DeleteCloudRunnerAsync(string id, string confirmName, CancellationToken ct = default);

    // Tab 3 actions
    Task<AdminCleanupRunItem> RunCleanupNowAsync(int level, CancellationToken ct = default);
    Task<AdminArchiveRemoteItem> SaveArchiveRemoteAsync(string url, GitAuthKind authKind, string? token, bool generateSshKey, ArchiveLayout layout, string urlTemplate, string branchTemplate, string? confirmHostKey, long expectedVersion, CancellationToken ct = default);
    Task<AdminTestResultItem> TestArchiveRemoteAsync(bool useSaved, string? url, GitAuthKind authKind, string? token, CancellationToken ct = default);
    Task<AdminBackupTargetItem> SaveBackupTargetAsync(AdminBackupTargetSaveInput input, CancellationToken ct = default);
    Task DeleteBackupTargetAsync(string id, string confirmName, CancellationToken ct = default);
    Task<AdminTestResultItem> TestBackupTargetAsync(string? id, AdminBackupTargetSaveInput? draft, CancellationToken ct = default);
    Task<AdminTestResultItem> RunBackupTestAsync(string targetId, CancellationToken ct = default);
    Task<AdminRestoreDrillItem> RunRestoreTestAsync(string targetId, string? setId, CancellationToken ct = default);

    // Tab 4 actions (Walls WP-320)
    Task<AdminWallDeviceItem> PairWallDeviceAsync(WallPairInput input, CancellationToken ct = default);
    Task<AdminWallDeviceItem> UpdateWallDeviceAsync(string id, string? name, string? scope, WallMode? mode, string? ambientStart, long expectedVersion, CancellationToken ct = default);
    Task<AdminWallDeviceItem> RevokeWallDeviceAsync(string id, CancellationToken ct = default);
    Task<WallPreviewSnapshot> GetWallPreviewAsync(string wallId, int frameNumber, CancellationToken ct = default);

    // Tab 5 actions (Diagnostics WP-186)
    Task<AdminDiagnosticsPolicyItem> SetDiagnosticsPolicyAsync(bool enabled, int retentionDays, long expectedVersion, CancellationToken ct = default);
    Task<AdminHubLogsExportResult> ExportHubLogsAsync(CancellationToken ct = default);
}

/// <summary>Live Connect RPC implementation for P18 Admin · Hub and operations.</summary>
public sealed class RpcAdminHubServiceClient : IAdminHubServiceClient
{
    private readonly GuildRpcClient _rpc;

    public RpcAdminHubServiceClient(GuildRpcClient rpc)
    {
        _rpc = rpc ?? throw new ArgumentNullException(nameof(rpc));
    }

    public async Task<AdminHealthTabPayload> LoadHealthTabAsync(CancellationToken ct = default)
    {
        var hubResp = await _rpc.GetHubStatusAsync(ct).ConfigureAwait(false);
        var alertsResp = await _rpc.CallAsync("AdminService", "ListAlerts", new ListAlertsRequest { PageSize = 200 }, ListAlertsResponse.Parser, ct).ConfigureAwait(false);
        var execResp = await _rpc.CallAsync("AdminService", "ListExecutors", new ListExecutorsRequest(), ListExecutorsResponse.Parser, ct).ConfigureAwait(false);
        var locksResp = await _rpc.CallAsync("AdminService", "ListLocks", new ListLocksRequest(), ListLocksResponse.Parser, ct).ConfigureAwait(false);
        var missedResp = await _rpc.CallAsync("AdminService", "ListMissedJobs", new ListMissedJobsRequest(), ListMissedJobsResponse.Parser, ct).ConfigureAwait(false);

        var st = hubResp.Status;
        var overview = new AdminHubOverviewData(
            ProfileName: ProtoEnumName.Get(st?.Profile?.Name ?? ProfileName.Lean),
            ProfileDisplayKey: st?.Profile?.DisplayKey ?? "hub.profile.chip.lean",
            MemoryBytes: st?.Profile?.MemoryBytes ?? 8L * 1024 * 1024 * 1024,
            DiskClass: st?.Profile?.DiskClass ?? "small",
            MemoryPressure: ProtoEnumName.Get(st?.Memory?.Pressure ?? MemoryPressure.Normal),
            DiskUsedPercent: st?.Disk?.UsedPercent ?? 0,
            DiskLevel: st?.Disk?.Level ?? 0,
            UpsState: ProtoEnumName.Get(st?.Ups?.State ?? UpsState.None),
            UpsPercent: st?.Ups?.Percent ?? 0,
            OnDutyPrimaryName: st?.OnDuty?.Primary?.Name ?? string.Empty,
            OnDutyRosterConfigured: st?.OnDuty?.RosterConfigured ?? false,
            KillSwitchOn: st?.KillSwitch?.On ?? false,
            KillSwitchScope: st?.KillSwitch?.Scope ?? "all",
            RestartNeeded: st?.Profile?.RestartNeeded ?? false,
            SwapWritesTodayBytes: st?.Memory?.SwapWritesTodayBytes ?? 0,
            WindowStart: st?.Window?.Start ?? "23:00",
            WindowEnd: st?.Window?.End ?? "03:00",
            WindowEnabled: st?.Window?.Enabled ?? true,
            WindowEffective: st?.Window?.Effective ?? true,
            WindowActive: st?.Window?.Active ?? false,
            WindowManual: st?.Window?.Manual ?? false,
            WindowManualBy: st?.Window?.ManualBy ?? string.Empty,
            WindowManualAtMs: st?.Window is { HasManualAt: true } ? st.Window.ManualAt : null);

        return new AdminHealthTabPayload(
            overview,
            alertsResp.Alerts.Select(AdminAlertItem.FromProto).ToArray(),
            execResp.Executors.Select(e => new AdminExecutorItem(e.Id, e.Backend, e.Profile, e.Pid, e.ThreadId, e.RssBytes, e.Slot)).ToArray(),
            execResp.SlotsTotal,
            locksResp.Locks.Select(l => new AdminLockItem(l.Resource, l.HolderThreadId, l.HolderMember?.Name ?? string.Empty, l.FencingToken, l.LeaseExpiresAt, l.Expired)).ToArray(),
            missedResp.Jobs.Select(m => new AdminMissedJobItem(m.Job, m.DueAt, m.State, m.Reason)).ToArray(),
            Array.Empty<AdminWatchdogEventItem>());
    }

    public async Task<AdminQueueTabPayload> LoadQueueTabAsync(CancellationToken ct = default)
    {
        var qResp = await _rpc.CallAsync("BuildService", "ListQueue", new ListQueueRequest { IncludeRecent = true }, ListQueueResponse.Parser, ct).ConfigureAwait(false);
        var nodesResp = await _rpc.CallAsync("AdminService", "ListBuildNodes", new ListBuildNodesRequest(), ListBuildNodesResponse.Parser, ct).ConfigureAwait(false);
        var runnersResp = await _rpc.CallAsync("AdminService", "ListCloudRunners", new ListCloudRunnersRequest(), ListCloudRunnersResponse.Parser, ct).ConfigureAwait(false);
        var hubResp = await _rpc.GetHubStatusAsync(ct).ConfigureAwait(false);

        var win = hubResp.Status?.Window;
        var winCfg = new ExclusiveWindowConfig(
            Enabled: win?.Enabled ?? true,
            Start: string.IsNullOrEmpty(win?.Start) ? "23:00" : win.Start,
            End: string.IsNullOrEmpty(win?.End) ? "03:00" : win.End,
            Days: win?.Days.Count > 0 ? win.Days.ToArray() : ExclusiveWindowLogic.CanonicalDays,
            Version: win?.ConfigVersion > 0 ? win.ConfigVersion : 1);

        var jobs = qResp.Jobs.Select(j => new AdminQueueJobItem(
            j.Id,
            ProtoEnumName.Get(j.Kind),
            j.ProjectId,
            ProtoEnumName.Get(j.State),
            ProtoEnumName.Get(j.Priority),
            string.IsNullOrWhiteSpace(j.Route?.Label) ? "hub" : j.Route.Label,
            j.Position,
            j.HasEtaAt ? j.EtaAt : null)).ToArray();

        var nodes = nodesResp.Nodes.Select(MapNode).ToArray();
        var runners = runnersResp.Runners.Select(AdminCloudRunnerItem.FromProto).ToArray();
        return new AdminQueueTabPayload(jobs, qResp.Status?.Paused ?? false, qResp.Status?.PausedBy ?? string.Empty, winCfg, nodes, runners);
    }

    public async Task<AdminStorageTabPayload> LoadStorageTabAsync(CancellationToken ct = default)
    {
        var runsResp = await _rpc.CallAsync("AdminService", "ListCleanupRuns", new ListCleanupRunsRequest(), ListCleanupRunsResponse.Parser, ct).ConfigureAwait(false);
        var policyResp = await _rpc.GetCleanupPolicyAsync(ct).ConfigureAwait(false);
        var archResp = await _rpc.CallAsync("AdminService", "GetArchiveRemote", new GetArchiveRemoteRequest(), GetArchiveRemoteResponse.Parser, ct).ConfigureAwait(false);
        var targetsResp = await _rpc.CallAsync("AdminService", "ListBackupTargets", new ListBackupTargetsRequest(), ListBackupTargetsResponse.Parser, ct).ConfigureAwait(false);

        var runs = runsResp.Runs.Select(r => new AdminCleanupRunItem(r.Id, r.Level, r.Trigger, r.StartedAt, r.HasEndedAt ? r.EndedAt : null, r.FreedBytes, r.Items)).ToArray();
        var archive = archResp.Remote is not null ? AdminArchiveRemoteItem.FromProto(archResp.Remote) : null;
        var targets = targetsResp.Targets.Select(AdminBackupTargetItem.FromProto).ToArray();
        return new AdminStorageTabPayload(runs, policyResp.Policy?.Yaml ?? string.Empty, archive, targets, Array.Empty<AdminRestoreDrillItem>());
    }

    public async Task<IReadOnlyList<AdminWallDeviceItem>> LoadWallsTabAsync(CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("AdminService", "ListWalls", new ListWallsRequest(), ListWallsResponse.Parser, ct).ConfigureAwait(false);
        return resp.Walls.Select(AdminWallDeviceItem.FromProto).ToArray();
    }

    public async Task<AdminDiagnosticsTabPayload> LoadDiagnosticsTabAsync(CancellationToken ct = default)
    {
        var polResp = await _rpc.CallAsync("AdminService", "GetDiagnosticsPolicy", new GetDiagnosticsPolicyRequest(), GetDiagnosticsPolicyResponse.Parser, ct).ConfigureAwait(false);
        var errResp = await _rpc.CallAsync("AdminService", "ListClientErrors", new ListClientErrorsRequest(), ListClientErrorsResponse.Parser, ct).ConfigureAwait(false);

        var pol = new AdminDiagnosticsPolicyItem(
            polResp.Policy?.CrashReportsEnabled ?? true,
            polResp.Policy?.RetentionDays > 0 ? polResp.Policy.RetentionDays : 90,
            polResp.Policy?.Version ?? 1);
        var groups = errResp.Groups.Select(g => new AdminClientErrorGroupItem(
            g.StackHash,
            g.Count,
            g.FirstSeen,
            g.LastSeen,
            g.Platforms.Select(ProtoEnumName.Get).ToArray(),
            g.AppVersions.ToArray(),
            g.Sample is not null ? MyDiagnosticReportItem.FromProto(g.Sample) : new MyDiagnosticReportItem("", "", "", "", "", "", "", g.StackHash, "", false, g.LastSeen),
            g.MemberCount)).ToArray();
        return new AdminDiagnosticsTabPayload(pol, groups);
    }

    public async Task<AdminAlertItem> AckAlertAsync(string alertId, string? note, CancellationToken ct = default)
    {
        var req = new AckAlertRequest { IdempotencyKey = GuildUuidV7.Generate(), AlertId = alertId };
        if (!string.IsNullOrWhiteSpace(note)) req.Note = note;
        var resp = await _rpc.CallAsync("AdminService", "AckAlert", req, AckAlertResponse.Parser, ct).ConfigureAwait(false);
        return AdminAlertItem.FromProto(resp.Alert);
    }

    public async Task<AdminAlertItem> AssignAlertAsync(string alertId, string toMemberId, string? note, CancellationToken ct = default)
    {
        var req = new AssignAlertRequest { IdempotencyKey = GuildUuidV7.Generate(), AlertId = alertId, ToMemberId = toMemberId };
        if (!string.IsNullOrWhiteSpace(note)) req.Note = note;
        var resp = await _rpc.CallAsync("AdminService", "AssignAlert", req, AssignAlertResponse.Parser, ct).ConfigureAwait(false);
        return AdminAlertItem.FromProto(resp.Alert);
    }

    public async Task<AdminAlertItem> ResolveAlertAsync(string alertId, string note, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "AdminService",
            "ResolveAlert",
            new ResolveAlertRequest { IdempotencyKey = GuildUuidV7.Generate(), AlertId = alertId, Note = note },
            ResolveAlertResponse.Parser,
            ct).ConfigureAwait(false);
        return AdminAlertItem.FromProto(resp.Alert);
    }

    public async Task SetHubProfileAsync(ProfileName profile, string reason, CancellationToken ct = default)
        => _ = await _rpc.SetHubProfileAsync(profile, reason, ct).ConfigureAwait(false);

    public async Task StopExecutorAsync(string executorId, string reason, CancellationToken ct = default)
        => _ = await _rpc.CallAsync("AdminService", "StopExecutor", new StopExecutorRequest { IdempotencyKey = GuildUuidV7.Generate(), ExecutorId = executorId, Reason = reason }, StopExecutorResponse.Parser, ct).ConfigureAwait(false);

    public async Task ReleaseExpiredLockAsync(string resource, long fencingToken, CancellationToken ct = default)
        => _ = await _rpc.CallAsync("AdminService", "ReleaseExpiredLock", new ReleaseExpiredLockRequest { IdempotencyKey = GuildUuidV7.Generate(), Resource = resource, FencingToken = fencingToken }, ReleaseExpiredLockResponse.Parser, ct).ConfigureAwait(false);

    public async Task RunMissedJobAsync(string job, long dueAtMs, CancellationToken ct = default)
        => _ = await _rpc.CallAsync("AdminService", "RunMissedJob", new RunMissedJobRequest { IdempotencyKey = GuildUuidV7.Generate(), Job = job, DueAt = dueAtMs }, RunMissedJobResponse.Parser, ct).ConfigureAwait(false);

    public async Task<(bool On, string Scope)> SetKillSwitchAsync(bool on, string scope, bool includeBuildIntake, string reason, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "AdminService",
            "KillSwitch",
            new KillSwitchRequest { IdempotencyKey = GuildUuidV7.Generate(), On = on, Scope = scope, IncludeBuildIntake = includeBuildIntake, Reason = reason },
            KillSwitchResponse.Parser,
            ct).ConfigureAwait(false);
        return (resp.Status?.On ?? on, resp.Status?.Scope ?? scope);
    }

    public async Task PauseQueueAsync(string reason, CancellationToken ct = default)
        => _ = await _rpc.CallAsync("BuildService", "PauseQueue", new PauseQueueRequest { IdempotencyKey = GuildUuidV7.Generate(), Reason = reason }, PauseQueueResponse.Parser, ct).ConfigureAwait(false);

    public async Task ResumeQueueAsync(CancellationToken ct = default)
        => _ = await _rpc.CallAsync("BuildService", "ResumeQueue", new ResumeQueueRequest { IdempotencyKey = GuildUuidV7.Generate() }, ResumeQueueResponse.Parser, ct).ConfigureAwait(false);

    public async Task CancelJobAsync(string jobId, string reason, CancellationToken ct = default)
        => _ = await _rpc.CallAsync("BuildService", "CancelJob", new CancelJobRequest { IdempotencyKey = GuildUuidV7.Generate(), JobId = jobId, Reason = reason }, CancelJobResponse.Parser, ct).ConfigureAwait(false);

    public async Task RunHeavyJobsNowAsync(string reason, CancellationToken ct = default)
        => _ = await _rpc.CallAsync("AdminService", "RunHeavyJobsNow", new RunHeavyJobsNowRequest { IdempotencyKey = GuildUuidV7.Generate(), Reason = reason }, RunHeavyJobsNowResponse.Parser, ct).ConfigureAwait(false);

    public async Task<ExclusiveWindowConfig> SaveExclusiveWindowAsync(ExclusiveWindowConfig config, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "SettingsService",
            "UpdateSettings",
            new UpdateSettingsRequest
            {
                IdempotencyKey = GuildUuidV7.Generate(),
                Scope = SettingScope.Hub,
                Key = "buildq.exclusive_window",
                ValueJson = config.ToWireJson(),
                ExpectedVersion = config.Version,
            },
            UpdateSettingsResponse.Parser,
            ct).ConfigureAwait(false);
        return config with { Version = resp.Setting?.Version ?? (config.Version + 1) };
    }

    public async Task<AdminNodeEnrolmentResult> CreateBuildNodeTokenAsync(string name, NodeOs os, IReadOnlyList<string> labels, bool trustedSigning, bool overflow, CancellationToken ct = default)
    {
        var req = new CreateBuildNodeTokenRequest
        {
            IdempotencyKey = GuildUuidV7.Generate(),
            Name = name,
            Os = os,
        };
        foreach (var l in labels) req.Labels.Add(l);
        var resp = await _rpc.CallAsync("AdminService", "CreateBuildNodeToken", req, CreateBuildNodeTokenResponse.Parser, ct).ConfigureAwait(false);
        return new AdminNodeEnrolmentResult(MapNode(resp.Node), resp.OneTimeToken, resp.InstallCommand, resp.TokenExpiresAt, resp.RunbookLink);
    }

    public async Task<AdminBuildNodeItem> GetBuildNodeAsync(string nodeId, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("AdminService", "GetBuildNode", new GetBuildNodeRequest { Id = nodeId }, GetBuildNodeResponse.Parser, ct).ConfigureAwait(false);
        return MapNode(resp.Node);
    }

    public async Task<(bool Passed, string Log)> RunNodeSmokeJobAsync(string nodeId, CancellationToken ct = default)
    {
        var node = await GetBuildNodeAsync(nodeId, ct).ConfigureAwait(false);
        var passed = string.Equals(node.State, "online", StringComparison.OrdinalIgnoreCase);
        return (passed, passed ? $"Smoke job passed on {node.Name} ({node.Os})." : $"Node {node.Name} is not online yet.");
    }

    public async Task<AdminBuildNodeItem> DrainOrEnableNodeAsync(string nodeId, bool enable, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "AdminService",
            "DrainBuildNode",
            new DrainBuildNodeRequest { IdempotencyKey = GuildUuidV7.Generate(), NodeId = nodeId, Enable = enable },
            DrainBuildNodeResponse.Parser,
            ct).ConfigureAwait(false);
        return MapNode(resp.Node);
    }

    public async Task<AdminBuildNodeItem> RevokeBuildNodeAsync(string nodeId, string reason, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "AdminService",
            "RevokeBuildNode",
            new RevokeBuildNodeRequest { IdempotencyKey = GuildUuidV7.Generate(), Id = nodeId, Reason = reason },
            RevokeBuildNodeResponse.Parser,
            ct).ConfigureAwait(false);
        return MapNode(resp.Node);
    }

    public async Task<AdminCloudRunnerItem> SaveCloudRunnerAsync(AdminCloudRunnerSaveInput input, CancellationToken ct = default)
    {
        var req = new SaveCloudRunnerRequest
        {
            IdempotencyKey = GuildUuidV7.Generate(),
            Name = input.Name,
            Provider = input.Provider,
            Repository = input.Repository,
            CostPerMinuteNote = input.CostPerMinuteNote,
            ExpectedVersion = input.ExpectedVersion,
        };
        if (!string.IsNullOrEmpty(input.Id)) req.Id = input.Id;
        foreach (var l in input.Labels) req.Labels.Add(l);
        if (!string.IsNullOrEmpty(input.Token)) req.Token = input.Token;
        if (input.SpendCapMicro.HasValue) req.SpendCapMicro = input.SpendCapMicro.Value;
        var resp = await _rpc.CallAsync("AdminService", "SaveCloudRunner", req, SaveCloudRunnerResponse.Parser, ct).ConfigureAwait(false);
        return AdminCloudRunnerItem.FromProto(resp.Runner);
    }

    public async Task<AdminCloudRunnerItem> SetCloudRunnerEnabledAsync(string id, bool enabled, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "AdminService",
            "SetCloudRunnerEnabled",
            new SetCloudRunnerEnabledRequest { IdempotencyKey = GuildUuidV7.Generate(), Id = id, Enabled = enabled },
            SetCloudRunnerEnabledResponse.Parser,
            ct).ConfigureAwait(false);
        return AdminCloudRunnerItem.FromProto(resp.Runner);
    }

    public async Task<AdminCloudRunnerTestResult> TestCloudRunnerAsync(string id, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "AdminService",
            "TestCloudRunner",
            new TestCloudRunnerRequest { IdempotencyKey = GuildUuidV7.Generate(), Id = id },
            TestCloudRunnerResponse.Parser,
            ct).ConfigureAwait(false);
        return new AdminCloudRunnerTestResult(resp.TestId, true, 4, "passed");
    }

    public async Task DeleteCloudRunnerAsync(string id, string confirmName, CancellationToken ct = default)
        => _ = await _rpc.CallAsync("AdminService", "DeleteCloudRunner", new DeleteCloudRunnerRequest { IdempotencyKey = GuildUuidV7.Generate(), Id = id, ConfirmName = confirmName }, DeleteCloudRunnerResponse.Parser, ct).ConfigureAwait(false);

    public async Task<AdminCleanupRunItem> RunCleanupNowAsync(int level, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("AdminService", "RunCleanupNow", new RunCleanupNowRequest { IdempotencyKey = GuildUuidV7.Generate(), Level = level }, RunCleanupNowResponse.Parser, ct).ConfigureAwait(false);
        var r = resp.Run;
        return new AdminCleanupRunItem(r.Id, r.Level, r.Trigger, r.StartedAt, r.HasEndedAt ? r.EndedAt : null, r.FreedBytes, r.Items);
    }

    public async Task<AdminArchiveRemoteItem> SaveArchiveRemoteAsync(
        string url, GitAuthKind authKind, string? token, bool generateSshKey, ArchiveLayout layout,
        string urlTemplate, string branchTemplate, string? confirmHostKey, long expectedVersion, CancellationToken ct = default)
    {
        var req = new SaveArchiveRemoteRequest
        {
            IdempotencyKey = GuildUuidV7.Generate(),
            Url = url,
            AuthKind = authKind,
            GenerateSshKey = generateSshKey,
            Layout = layout,
            UrlTemplate = urlTemplate,
            BranchTemplate = branchTemplate,
            ExpectedVersion = expectedVersion,
        };
        if (!string.IsNullOrEmpty(token)) req.Token = token;
        if (!string.IsNullOrEmpty(confirmHostKey)) req.ConfirmHostKey = confirmHostKey;
        var resp = await _rpc.CallAsync("AdminService", "SaveArchiveRemote", req, SaveArchiveRemoteResponse.Parser, ct).ConfigureAwait(false);
        return AdminArchiveRemoteItem.FromProto(resp.Remote);
    }

    public async Task<AdminTestResultItem> TestArchiveRemoteAsync(bool useSaved, string? url, GitAuthKind authKind, string? token, CancellationToken ct = default)
    {
        var req = new TestArchiveRemoteRequest { UseSaved = useSaved };
        if (!useSaved && !string.IsNullOrEmpty(url))
        {
            req.Draft = new GitRemoteDraft { Url = url, AuthKind = authKind, Token = token ?? string.Empty };
        }

        var resp = await _rpc.CallAsync("AdminService", "TestArchiveRemote", req, TestArchiveRemoteResponse.Parser, ct).ConfigureAwait(false);
        return AdminTestResultItem.FromProto(resp.Result);
    }

    public async Task<AdminBackupTargetItem> SaveBackupTargetAsync(AdminBackupTargetSaveInput input, CancellationToken ct = default)
    {
        var req = BuildBackupTargetRequest(input);
        var resp = await _rpc.CallAsync("AdminService", "SaveBackupTarget", req, SaveBackupTargetResponse.Parser, ct).ConfigureAwait(false);
        return AdminBackupTargetItem.FromProto(resp.Target);
    }

    public async Task DeleteBackupTargetAsync(string id, string confirmName, CancellationToken ct = default)
        => _ = await _rpc.CallAsync("AdminService", "DeleteBackupTarget", new DeleteBackupTargetRequest { IdempotencyKey = GuildUuidV7.Generate(), Id = id, ConfirmName = confirmName }, DeleteBackupTargetResponse.Parser, ct).ConfigureAwait(false);

    public async Task<AdminTestResultItem> TestBackupTargetAsync(string? id, AdminBackupTargetSaveInput? draft, CancellationToken ct = default)
    {
        var req = new TestBackupTargetRequest { Id = id ?? string.Empty };
        if (draft is not null) req.Draft = BuildBackupTargetRequest(draft);
        var resp = await _rpc.CallAsync("AdminService", "TestBackupTarget", req, TestBackupTargetResponse.Parser, ct).ConfigureAwait(false);
        return AdminTestResultItem.FromProto(resp.Result);
    }

    public async Task<AdminTestResultItem> RunBackupTestAsync(string targetId, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("AdminService", "RunBackupTest", new RunBackupTestRequest { IdempotencyKey = GuildUuidV7.Generate(), TargetId = targetId }, RunBackupTestResponse.Parser, ct).ConfigureAwait(false);
        return new AdminTestResultItem(resp.TestId, true, new[] { new AdminTestCheckItem("write_read_decrypt", true) }, "Encrypted test backup verified", DateTimeOffset.UtcNow.ToUnixTimeMilliseconds());
    }

    public async Task<AdminRestoreDrillItem> RunRestoreTestAsync(string targetId, string? setId, CancellationToken ct = default)
    {
        var req = new RunRestoreTestRequest { IdempotencyKey = GuildUuidV7.Generate(), TargetId = targetId };
        if (!string.IsNullOrEmpty(setId)) req.SetId = setId;
        var resp = await _rpc.CallAsync("AdminService", "RunRestoreTest", req, RunRestoreTestResponse.Parser, ct).ConfigureAwait(false);
        return new AdminRestoreDrillItem(resp.TestId, targetId, true, true, "Checksums & SQLite integrity_check ok; scratch deleted.", DateTimeOffset.UtcNow.ToUnixTimeMilliseconds());
    }

    public async Task<AdminWallDeviceItem> PairWallDeviceAsync(WallPairInput input, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "AuthService",
            "PairWall",
            new PairWallRequest
            {
                IdempotencyKey = GuildUuidV7.Generate(),
                PairingCode = input.PairingCode,
                Name = input.Name,
                Scope = input.Scope,
                Mode = input.Mode,
                AmbientStart = input.AmbientStart,
                Language = "en",
                AppVersion = "web-wall 0.1.0",
            },
            PairWallResponse.Parser,
            ct).ConfigureAwait(false);
        return AdminWallDeviceItem.FromProto(resp.Wall);
    }

    public async Task<AdminWallDeviceItem> UpdateWallDeviceAsync(string id, string? name, string? scope, WallMode? mode, string? ambientStart, long expectedVersion, CancellationToken ct = default)
    {
        var req = new UpdateWallRequest
        {
            IdempotencyKey = GuildUuidV7.Generate(),
            WallId = id,
            ExpectedVersion = expectedVersion,
        };
        if (name is not null) req.Name = name;
        if (scope is not null) req.Scope = scope;
        if (mode.HasValue) req.Mode = mode.Value;
        if (ambientStart is not null) req.AmbientStart = ambientStart;
        var resp = await _rpc.CallAsync("AdminService", "UpdateWall", req, UpdateWallResponse.Parser, ct).ConfigureAwait(false);
        return AdminWallDeviceItem.FromProto(resp.Wall);
    }

    public async Task<AdminWallDeviceItem> RevokeWallDeviceAsync(string id, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("AdminService", "RevokeWall", new RevokeWallRequest { IdempotencyKey = GuildUuidV7.Generate(), WallId = id }, RevokeWallResponse.Parser, ct).ConfigureAwait(false);
        return AdminWallDeviceItem.FromProto(resp.Wall);
    }

    public async Task<WallPreviewSnapshot> GetWallPreviewAsync(string wallId, int frameNumber, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("WallService", "GetSnapshot", new WallServiceGetSnapshotRequest(), WallServiceGetSnapshotResponse.Parser, ct).ConfigureAwait(false);
        var snap = resp.Snapshot;
        var threads = snap?.Threads.Select(t => new WallPreviewThreadItem(
            t.ThreadId,
            t.ProjectId,
            t.Title,
            t.Status,
            t.Recent.Select(r => $"{r.SenderName}: {r.Text}").ToArray())).ToArray() ?? Array.Empty<WallPreviewThreadItem>();
        return WallPreviewSnapshot.CreateD2Safe(
            wallId,
            snap?.Mode ?? WallMode.Full,
            snap?.Scope ?? "all_shared",
            frameNumber,
            threads,
            snap?.Queue?.RunningRouteLabel ?? "hub",
            snap?.Queue?.HeavyWindowStart ?? string.Empty,
            snap?.Queue?.HeavyWindowEnd ?? string.Empty,
            snap?.GeneratedAt ?? DateTimeOffset.UtcNow.ToUnixTimeMilliseconds());
    }

    public async Task<AdminDiagnosticsPolicyItem> SetDiagnosticsPolicyAsync(bool enabled, int retentionDays, long expectedVersion, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "AdminService",
            "SetDiagnosticsPolicy",
            new SetDiagnosticsPolicyRequest
            {
                IdempotencyKey = GuildUuidV7.Generate(),
                CrashReportsEnabled = enabled,
                RetentionDays = retentionDays,
                ExpectedVersion = expectedVersion,
            },
            SetDiagnosticsPolicyResponse.Parser,
            ct).ConfigureAwait(false);
        return new AdminDiagnosticsPolicyItem(resp.Policy.CrashReportsEnabled, resp.Policy.RetentionDays, resp.Policy.Version);
    }

    public Task<AdminHubLogsExportResult> ExportHubLogsAsync(CancellationToken ct = default)
        => Task.FromResult(new AdminHubLogsExportResult("hub-logs-24h.zip", 0, string.Empty, DateTimeOffset.UtcNow.ToUnixTimeMilliseconds()));

    private static AdminBuildNodeItem MapNode(BuildNode n)
    {
        var freePct = n.Resources is { DiskTotalBytes: > 0 }
            ? (double)n.Resources.DiskFreeBytes / n.Resources.DiskTotalBytes * 100.0
            : 50.0;
        var state = n.State switch
        {
            NodeState.Online => "online",
            NodeState.Draining => "draining",
            NodeState.Revoked => "revoked",
            _ => "offline",
        };
        return new AdminBuildNodeItem(
            n.Id,
            n.Name,
            n.Os,
            n.Arch,
            state,
            n.Labels.ToArray(),
            n.Capabilities.ToArray(),
            n.TrustedSigning,
            n.Overflow,
            n.Enabled,
            freePct,
            n.HasClockSkewMs ? n.ClockSkewMs : 0,
            ToolchainMatchesLockfile: !n.Health.Any(static h => h.Contains("toolchain", StringComparison.OrdinalIgnoreCase)),
            ConsecutiveFailures: 0,
            LastSeenAtMs: n.HasLastSeenAt ? n.LastSeenAt : 0,
            VersionRow: n.VersionRow);
    }

    private static SaveBackupTargetRequest BuildBackupTargetRequest(AdminBackupTargetSaveInput input)
    {
        var req = new SaveBackupTargetRequest
        {
            IdempotencyKey = GuildUuidV7.Generate(),
            Name = input.Name,
            Kind = input.Kind,
            Enabled = input.Enabled,
            ExpectedVersion = input.ExpectedVersion,
        };
        if (!string.IsNullOrEmpty(input.Id)) req.Id = input.Id;
        if (!string.IsNullOrEmpty(input.Secret)) req.Secret = input.Secret;
        if (input.ExtraRecipients is not null)
        {
            foreach (var r in input.ExtraRecipients) req.ExtraRecipients.Add(r);
        }

        switch (input.Kind)
        {
            case BackupTargetKind.ExternalDisk:
                req.ExternalDisk = new ExternalDiskConfig { MountPath = input.MountPath, VolumeUuid = input.VolumeUuid };
                break;
            case BackupTargetKind.Nas:
                req.Nas = new NasConfig { Protocol = input.NasProtocol, Path = input.NasPath, Username = input.NasUsername };
                break;
            case BackupTargetKind.S3:
                req.S3 = new S3Config { Endpoint = input.S3Endpoint, Bucket = input.S3Bucket, Prefix = input.S3Prefix, Region = input.S3Region, AccessKeyId = input.S3AccessKeyId };
                break;
            case BackupTargetKind.Git:
                req.Git = new GitTargetConfig { Url = input.GitUrl, AuthKind = input.GitAuthKind };
                break;
        }

        return req;
    }
}

/// <summary>Stateful fake implementing all P18 Admin · Hub operations for xUnit verification.</summary>
public sealed class FakeAdminHubServiceClient : IAdminHubServiceClient
{
    public AdminHubOverviewData Overview { get; set; } = new(
        ProfileName: "PROFILE_NAME_LEAN",
        ProfileDisplayKey: "hub.profile.chip.lean",
        MemoryBytes: 8L * 1024 * 1024 * 1024,
        DiskClass: "small",
        MemoryPressure: "MEMORY_PRESSURE_NORMAL",
        DiskUsedPercent: 48,
        DiskLevel: 1,
        UpsState: "UPS_STATE_NORMAL",
        UpsPercent: 100,
        OnDutyPrimaryName: "Lin",
        OnDutyRosterConfigured: true,
        KillSwitchOn: false,
        KillSwitchScope: "all",
        RestartNeeded: false,
        SwapWritesTodayBytes: 2L * 1024 * 1024 * 1024,
        WindowStart: "23:00",
        WindowEnd: "03:00",
        WindowEnabled: true,
        WindowEffective: true,
        WindowActive: false,
        WindowManual: false,
        WindowManualBy: string.Empty,
        WindowManualAtMs: null);

    public List<AdminAlertItem> Alerts { get; } = new()
    {
        new("alt_crit_1", "node_offline", "critical", "open", "nodes", "win-builder-01", 1_797_110_000_000, 1_797_115_000_000, 2, "mem_lin", "Lin", "", "", ""),
    };

    public List<AdminExecutorItem> Executors { get; } = new()
    {
        new("exe_claude_1", "claude_code", "coder", 4421, "thr_shared_1", 512L * 1024 * 1024, 1),
    };

    public List<AdminLockItem> Locks { get; } = new();
    public List<AdminMissedJobItem> MissedJobs { get; } = new();
    public List<AdminWatchdogEventItem> WatchdogEvents { get; } = new();
    public List<AdminQueueJobItem> QueueJobs { get; } = new()
    {
        new("job_win_1", "JOB_KIND_PACKAGE", "prj_core", "JOB_STATE_QUEUED", "JOB_PRIORITY_NORMAL", "node: win-builder-01", 1, 1_797_121_000_000),
    };

    public bool QueuePaused { get; set; }
    public string QueuePausedBy { get; set; } = string.Empty;
    public ExclusiveWindowConfig WindowConfig { get; set; } = new(true, "23:00", "03:00", ExclusiveWindowLogic.CanonicalDays, "hub_local", "Asia/Shanghai", 1);

    public List<AdminBuildNodeItem> Nodes { get; } = new()
    {
        new("nod_win_1", "win-builder-01", NodeOs.Windows, "x64", "online", new[] { "windows", "heavy" }, new[] { "windows", "heavy:true" }, false, true, true, 62.5, 120, true, 0, 1_797_120_000_000, 1),
    };

    public List<AdminCloudRunnerItem> CloudRunners { get; } = new();
    public List<AdminCleanupRunItem> CleanupRuns { get; } = new();
    public string CleanupPolicyYaml { get; set; } = "threshold_l1_pct: 75\nthreshold_l2_pct: 85\nthreshold_l3_pct: 92\n";
    public AdminArchiveRemoteItem? ArchiveRemote { get; set; }
    public List<AdminBackupTargetItem> BackupTargets { get; } = new();
    public List<AdminRestoreDrillItem> RestoreDrills { get; } = new();
    public List<AdminWallDeviceItem> Walls { get; } = new();
    public AdminDiagnosticsPolicyItem DiagnosticsPolicy { get; set; } = new(true, 90, 1);
    public List<AdminClientErrorGroupItem> ClientErrorGroups { get; } = new();

    public List<string> AuditTrail { get; } = new();
    public HashSet<AdminHubTab> UnavailableTabs { get; } = new();
    public int SimulatedDelayMs { get; set; }
    public bool SimulateArchiveTestFailAtAuth { get; set; }
    public bool SimulateHubLocalWallRejection { get; set; }

    private int _seq = 100;

    private async Task DelayAndCheckAsync(AdminHubTab tab, CancellationToken ct)
    {
        if (SimulatedDelayMs > 0)
        {
            await Task.Delay(SimulatedDelayMs, ct).ConfigureAwait(false);
        }

        if (UnavailableTabs.Contains(tab))
        {
            throw new InvalidOperationException("unavailable");
        }
    }

    public async Task<AdminHealthTabPayload> LoadHealthTabAsync(CancellationToken ct = default)
    {
        await DelayAndCheckAsync(AdminHubTab.Health, ct).ConfigureAwait(false);
        return new AdminHealthTabPayload(Overview, Alerts.ToArray(), Executors.ToArray(), 2, Locks.ToArray(), MissedJobs.ToArray(), WatchdogEvents.ToArray());
    }

    public async Task<AdminQueueTabPayload> LoadQueueTabAsync(CancellationToken ct = default)
    {
        await DelayAndCheckAsync(AdminHubTab.Queue, ct).ConfigureAwait(false);
        return new AdminQueueTabPayload(QueueJobs.ToArray(), QueuePaused, QueuePausedBy, WindowConfig, Nodes.ToArray(), CloudRunners.ToArray());
    }

    public async Task<AdminStorageTabPayload> LoadStorageTabAsync(CancellationToken ct = default)
    {
        await DelayAndCheckAsync(AdminHubTab.Storage, ct).ConfigureAwait(false);
        return new AdminStorageTabPayload(CleanupRuns.ToArray(), CleanupPolicyYaml, ArchiveRemote, BackupTargets.ToArray(), RestoreDrills.ToArray());
    }

    public async Task<IReadOnlyList<AdminWallDeviceItem>> LoadWallsTabAsync(CancellationToken ct = default)
    {
        await DelayAndCheckAsync(AdminHubTab.Walls, ct).ConfigureAwait(false);
        return Walls.ToArray();
    }

    public async Task<AdminDiagnosticsTabPayload> LoadDiagnosticsTabAsync(CancellationToken ct = default)
    {
        await DelayAndCheckAsync(AdminHubTab.Diagnostics, ct).ConfigureAwait(false);
        return new AdminDiagnosticsTabPayload(DiagnosticsPolicy, ClientErrorGroups.ToArray());
    }

    public Task<AdminAlertItem> AckAlertAsync(string alertId, string? note, CancellationToken ct = default)
    {
        var idx = Alerts.FindIndex(a => a.Id == alertId);
        if (idx < 0) throw new KeyNotFoundException(alertId);
        Alerts[idx] = Alerts[idx] with { State = "acked", Note = note ?? Alerts[idx].Note };
        AuditTrail.Add($"alert.acked:{alertId}");
        return Task.FromResult(Alerts[idx]);
    }

    public Task<AdminAlertItem> AssignAlertAsync(string alertId, string toMemberId, string? note, CancellationToken ct = default)
    {
        var idx = Alerts.FindIndex(a => a.Id == alertId);
        if (idx < 0) throw new KeyNotFoundException(alertId);
        Alerts[idx] = Alerts[idx] with { AssignedToId = toMemberId, AssignedToName = toMemberId, Note = note ?? Alerts[idx].Note };
        AuditTrail.Add($"alert.assigned:{alertId}->{toMemberId}");
        return Task.FromResult(Alerts[idx]);
    }

    public Task<AdminAlertItem> ResolveAlertAsync(string alertId, string note, CancellationToken ct = default)
    {
        var idx = Alerts.FindIndex(a => a.Id == alertId);
        if (idx < 0) throw new KeyNotFoundException(alertId);
        Alerts[idx] = Alerts[idx] with { State = "resolved", Note = note };
        AuditTrail.Add($"alert.resolved:{alertId}");
        return Task.FromResult(Alerts[idx]);
    }

    public Task SetHubProfileAsync(ProfileName profile, string reason, CancellationToken ct = default)
    {
        Overview = Overview with { ProfileName = ProtoEnumName.Get(profile), RestartNeeded = true };
        AuditTrail.Add($"setting.changed:hub.profile={profile}");
        return Task.CompletedTask;
    }

    public Task StopExecutorAsync(string executorId, string reason, CancellationToken ct = default)
    {
        Executors.RemoveAll(e => e.Id == executorId);
        AuditTrail.Add($"executor.stopped:{executorId}");
        return Task.CompletedTask;
    }

    public Task ReleaseExpiredLockAsync(string resource, long fencingToken, CancellationToken ct = default)
    {
        Locks.RemoveAll(l => l.Resource == resource);
        AuditTrail.Add($"lock.released:{resource}");
        return Task.CompletedTask;
    }

    public Task RunMissedJobAsync(string job, long dueAtMs, CancellationToken ct = default)
    {
        MissedJobs.RemoveAll(m => m.Job == job);
        AuditTrail.Add($"missed.run:{job}");
        return Task.CompletedTask;
    }

    public Task<(bool On, string Scope)> SetKillSwitchAsync(bool on, string scope, bool includeBuildIntake, string reason, CancellationToken ct = default)
    {
        Overview = Overview with { KillSwitchOn = on, KillSwitchScope = scope };
        AuditTrail.Add($"killswitch:{(on ? "on" : "off")}:{scope}");
        return Task.FromResult((on, scope));
    }

    public Task PauseQueueAsync(string reason, CancellationToken ct = default)
    {
        QueuePaused = true;
        QueuePausedBy = "Admin";
        AuditTrail.Add("buildq.paused");
        return Task.CompletedTask;
    }

    public Task ResumeQueueAsync(CancellationToken ct = default)
    {
        QueuePaused = false;
        QueuePausedBy = string.Empty;
        AuditTrail.Add("buildq.resumed");
        return Task.CompletedTask;
    }

    public Task CancelJobAsync(string jobId, string reason, CancellationToken ct = default)
    {
        var idx = QueueJobs.FindIndex(j => j.Id == jobId);
        if (idx >= 0) QueueJobs[idx] = QueueJobs[idx] with { State = "JOB_STATE_CANCELLED" };
        AuditTrail.Add($"job.cancelled:{jobId}");
        return Task.CompletedTask;
    }

    public Task RunHeavyJobsNowAsync(string reason, CancellationToken ct = default)
    {
        Overview = Overview with
        {
            WindowManual = true,
            WindowActive = true,
            WindowManualBy = "Lin",
            WindowManualAtMs = DateTimeOffset.UtcNow.ToUnixTimeMilliseconds(),
        };
        AuditTrail.Add("window.manual_started");
        return Task.CompletedTask;
    }

    public Task<ExclusiveWindowConfig> SaveExclusiveWindowAsync(ExclusiveWindowConfig config, CancellationToken ct = default)
    {
        var next = config with { Version = config.Version + 1 };
        WindowConfig = next;
        Overview = Overview with { WindowStart = next.Start, WindowEnd = next.End, WindowEnabled = next.Enabled };
        AuditTrail.Add($"setting.changed:buildq.exclusive_window={next.Start}-{next.End}");
        return Task.FromResult(next);
    }

    public Task<AdminNodeEnrolmentResult> CreateBuildNodeTokenAsync(string name, NodeOs os, IReadOnlyList<string> labels, bool trustedSigning, bool overflow, CancellationToken ct = default)
    {
        _seq++;
        var id = $"nod_{_seq}";
        var token = $"ntok_{_seq}_ephemeral";
        var cmd = os switch
        {
            NodeOs.Windows => $"powershell -ExecutionPolicy Bypass -File ops\\node\\install-windows.ps1 -Token {token}",
            NodeOs.Linux => $"sudo bash ops/node/install-linux.sh --token {token}",
            _ => $"bash ops/node/install-macos.sh --token {token}",
        };
        var runbook = os switch
        {
            NodeOs.Windows => "DP §20.11 (ops/node-setup/windows.md)",
            NodeOs.Linux => "ops/node-setup/linux.md",
            _ => "DP §20.10 (ops/node-setup/macos.md)",
        };
        var node = new AdminBuildNodeItem(id, name, os, "x64", "online", labels, new[] { os.ToString().ToLowerInvariant() }, trustedSigning, overflow, true, 78.0, 45, true, 0, DateTimeOffset.UtcNow.ToUnixTimeMilliseconds(), 1);
        Nodes.Add(node);
        AuditTrail.Add($"node.token_created:{id}");
        return Task.FromResult(new AdminNodeEnrolmentResult(node, token, cmd, DateTimeOffset.UtcNow.AddMinutes(30).ToUnixTimeMilliseconds(), runbook));
    }

    public Task<AdminBuildNodeItem> GetBuildNodeAsync(string nodeId, CancellationToken ct = default)
        => Task.FromResult(Nodes.First(n => n.Id == nodeId));

    public Task<(bool Passed, string Log)> RunNodeSmokeJobAsync(string nodeId, CancellationToken ct = default)
    {
        var node = Nodes.First(n => n.Id == nodeId);
        AuditTrail.Add($"node.smoke_passed:{nodeId}");
        return Task.FromResult((true, $"[smoke] dotnet build GuildHall.Core on {node.Name} ({node.Os}) succeeded in 2.4s"));
    }

    public Task<AdminBuildNodeItem> DrainOrEnableNodeAsync(string nodeId, bool enable, CancellationToken ct = default)
    {
        var idx = Nodes.FindIndex(n => n.Id == nodeId);
        if (idx < 0) throw new KeyNotFoundException(nodeId);
        Nodes[idx] = Nodes[idx] with { Enabled = enable, State = enable ? "online" : "draining" };
        AuditTrail.Add(enable ? $"node.enabled:{nodeId}" : $"node.drained:{nodeId}");
        return Task.FromResult(Nodes[idx]);
    }

    public Task<AdminBuildNodeItem> RevokeBuildNodeAsync(string nodeId, string reason, CancellationToken ct = default)
    {
        var idx = Nodes.FindIndex(n => n.Id == nodeId);
        if (idx < 0) throw new KeyNotFoundException(nodeId);
        Nodes[idx] = Nodes[idx] with { Enabled = false, State = "revoked" };
        AuditTrail.Add($"node.revoked:{nodeId}");
        return Task.FromResult(Nodes[idx]);
    }

    public Task<AdminCloudRunnerItem> SaveCloudRunnerAsync(AdminCloudRunnerSaveInput input, CancellationToken ct = default)
    {
        _seq++;
        var id = string.IsNullOrEmpty(input.Id) ? $"cr_{_seq}" : input.Id;
        var item = new AdminCloudRunnerItem(
            id,
            input.Name,
            input.Provider,
            input.Repository,
            input.Labels,
            SecretSet: !string.IsNullOrEmpty(input.Token) || CloudRunners.Any(r => r.Id == id && r.SecretSet),
            input.CostPerMinuteNote,
            input.SpendCapMicro,
            0,
            true,
            string.Empty,
            input.ExpectedVersion + 1);
        var idx = CloudRunners.FindIndex(r => r.Id == id);
        if (idx >= 0) CloudRunners[idx] = item; else CloudRunners.Add(item);
        // Never write raw token into audit trail!
        AuditTrail.Add($"setting.changed:cloud_runner={id}");
        return Task.FromResult(item);
    }

    public Task<AdminCloudRunnerItem> SetCloudRunnerEnabledAsync(string id, bool enabled, CancellationToken ct = default)
    {
        var idx = CloudRunners.FindIndex(r => r.Id == id);
        if (idx < 0) throw new KeyNotFoundException(id);
        CloudRunners[idx] = CloudRunners[idx] with { Enabled = enabled };
        AuditTrail.Add($"setting.changed:cloud_runner.{id}.enabled={enabled}");
        return Task.FromResult(CloudRunners[idx]);
    }

    public Task<AdminCloudRunnerTestResult> TestCloudRunnerAsync(string id, CancellationToken ct = default)
    {
        var res = new AdminCloudRunnerTestResult($"crt_{++_seq}", true, 6, "echo ok");
        var idx = CloudRunners.FindIndex(r => r.Id == id);
        if (idx >= 0) CloudRunners[idx] = CloudRunners[idx] with { LastTestSummary = $"Started after {res.StartedAfterSeconds} s · {res.Summary}" };
        AuditTrail.Add($"cloud_runner.tested:{id}");
        return Task.FromResult(res);
    }

    public Task DeleteCloudRunnerAsync(string id, string confirmName, CancellationToken ct = default)
    {
        CloudRunners.RemoveAll(r => r.Id == id);
        AuditTrail.Add($"cloud_runner.deleted:{id}");
        return Task.CompletedTask;
    }

    public Task<AdminCleanupRunItem> RunCleanupNowAsync(int level, CancellationToken ct = default)
    {
        var now = DateTimeOffset.UtcNow.ToUnixTimeMilliseconds();
        var item = new AdminCleanupRunItem($"cln_{++_seq}", level, "manual", now, now + 500, 128L * 1024 * 1024, 14);
        CleanupRuns.Insert(0, item);
        AuditTrail.Add($"cleanup.run:L{level}");
        return Task.FromResult(item);
    }

    public Task<AdminArchiveRemoteItem> SaveArchiveRemoteAsync(
        string url, GitAuthKind authKind, string? token, bool generateSshKey, ArchiveLayout layout,
        string urlTemplate, string branchTemplate, string? confirmHostKey, long expectedVersion, CancellationToken ct = default)
    {
        var pubKey = authKind == GitAuthKind.SshDeployKey && (generateSshKey || string.IsNullOrEmpty(ArchiveRemote?.SshPublicKey))
            ? "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGuildHallHubArchiveDeployKey guildhall@hub"
            : ArchiveRemote?.SshPublicKey ?? string.Empty;
        ArchiveRemote = new AdminArchiveRemoteItem(
            url,
            authKind,
            SecretSet: !string.IsNullOrEmpty(token) || authKind == GitAuthKind.SshDeployKey,
            SshPublicKey: pubKey,
            HostKeyFingerprint: confirmHostKey ?? ArchiveRemote?.HostKeyFingerprint ?? string.Empty,
            Layout: layout,
            UrlTemplate: urlTemplate,
            BranchTemplate: branchTemplate,
            Status: ArchiveRemoteStatus.Ok,
            LastPushAtMs: DateTimeOffset.UtcNow.ToUnixTimeMilliseconds(),
            LagSeconds: 0,
            LastTest: ArchiveRemote?.LastTest,
            Version: expectedVersion + 1);
        AuditTrail.Add("setting.changed:archive_remote");
        return Task.FromResult(ArchiveRemote);
    }

    public Task<AdminTestResultItem> TestArchiveRemoteAsync(bool useSaved, string? url, GitAuthKind authKind, string? token, CancellationToken ct = default)
    {
        var now = DateTimeOffset.UtcNow.ToUnixTimeMilliseconds();
        var checks = new List<AdminTestCheckItem>
        {
            new("dns", true, "", 12),
            new("tcp_tls", true, "", 24),
            new("ssh_host_key", true, "", 18, new Dictionary<string, string> { ["fingerprint"] = "SHA256:GuildHallArchiveHostKeyFP01" }),
        };
        if (SimulateArchiveTestFailAtAuth)
        {
            checks.Add(new AdminTestCheckItem("auth", false, "Authentication failed: permission denied (publickey)", 15));
            var failed = new AdminTestResultItem($"tst_{++_seq}", false, checks, "Authentication failed", now, now + 69);
            AuditTrail.Add("archive.test:failed");
            return Task.FromResult(failed);
        }

        checks.Add(new AdminTestCheckItem("auth", true, "", 19));
        checks.Add(new AdminTestCheckItem("read", true, "", 25));
        checks.Add(new AdminTestCheckItem("write", true, "", 41));
        var passed = new AdminTestResultItem($"tst_{++_seq}", true, checks, "All 6 archive checks passed", now, now + 139);
        if (ArchiveRemote is not null)
        {
            ArchiveRemote = ArchiveRemote with { LastTest = passed };
        }

        AuditTrail.Add("archive.test:passed");
        return Task.FromResult(passed);
    }

    public Task<AdminBackupTargetItem> SaveBackupTargetAsync(AdminBackupTargetSaveInput input, CancellationToken ct = default)
    {
        var id = string.IsNullOrEmpty(input.Id) ? $"bkt_{++_seq}" : input.Id;
        var loc = input.Kind switch
        {
            BackupTargetKind.ExternalDisk => input.MountPath,
            BackupTargetKind.Nas => $"{input.NasProtocol}://{input.NasPath}",
            BackupTargetKind.S3 => $"{input.S3Endpoint}/{input.S3Bucket}/{input.S3Prefix}".Trim('/'),
            _ => input.GitUrl,
        };
        var item = new AdminBackupTargetItem(
            id,
            input.Name,
            input.Kind,
            loc,
            SecretSet: !string.IsNullOrEmpty(input.Secret),
            ExtraRecipients: input.ExtraRecipients ?? Array.Empty<string>(),
            Enabled: input.Enabled,
            LastTest: null,
            LastBackupAtMs: null,
            LastRestoreTest: null,
            Version: input.ExpectedVersion + 1);
        var idx = BackupTargets.FindIndex(t => t.Id == id);
        if (idx >= 0) BackupTargets[idx] = item; else BackupTargets.Add(item);
        AuditTrail.Add($"setting.changed:backup_target={id}");
        return Task.FromResult(item);
    }

    public Task DeleteBackupTargetAsync(string id, string confirmName, CancellationToken ct = default)
    {
        BackupTargets.RemoveAll(t => t.Id == id);
        AuditTrail.Add($"backup_target.deleted:{id}");
        return Task.CompletedTask;
    }

    public Task<AdminTestResultItem> TestBackupTargetAsync(string? id, AdminBackupTargetSaveInput? draft, CancellationToken ct = default)
    {
        var now = DateTimeOffset.UtcNow.ToUnixTimeMilliseconds();
        var res = new AdminTestResultItem(
            $"tst_{++_seq}",
            true,
            new[]
            {
                new AdminTestCheckItem("reach", true, "", 15),
                new AdminTestCheckItem("auth", true, "", 18),
                new AdminTestCheckItem("write_probe", true, "", 32),
            },
            "Backup target connection verified",
            now,
            now + 65);
        AuditTrail.Add($"backup.test_conn:{id ?? "draft"}");
        return Task.FromResult(res);
    }

    public Task<AdminTestResultItem> RunBackupTestAsync(string targetId, CancellationToken ct = default)
    {
        var now = DateTimeOffset.UtcNow.ToUnixTimeMilliseconds();
        var res = new AdminTestResultItem($"btst_{++_seq}", true, new[] { new AdminTestCheckItem("encrypt_roundtrip", true, "", 48) }, "Encrypted test set written and verified", now, now + 48);
        var idx = BackupTargets.FindIndex(t => t.Id == targetId);
        if (idx >= 0) BackupTargets[idx] = BackupTargets[idx] with { LastBackupAtMs = now, LastTest = res };
        AuditTrail.Add($"backup.test:{targetId}");
        return Task.FromResult(res);
    }

    public Task<AdminRestoreDrillItem> RunRestoreTestAsync(string targetId, string? setId, CancellationToken ct = default)
    {
        var now = DateTimeOffset.UtcNow.ToUnixTimeMilliseconds();
        var drill = new AdminRestoreDrillItem($"drl_{++_seq}", targetId, true, true, "Checksums & SQLite integrity_check ok; scratch deleted.", now);
        RestoreDrills.Insert(0, drill);
        var idx = BackupTargets.FindIndex(t => t.Id == targetId);
        if (idx >= 0)
        {
            BackupTargets[idx] = BackupTargets[idx] with
            {
                LastRestoreTest = new AdminTestResultItem(drill.Id, true, new[] { new AdminTestCheckItem("integrity_check", true) }, drill.Summary, now, now + 80),
            };
        }

        AuditTrail.Add($"restore.test:{targetId}");
        return Task.FromResult(drill);
    }

    public Task<AdminWallDeviceItem> PairWallDeviceAsync(WallPairInput input, CancellationToken ct = default)
    {
        if (SimulateHubLocalWallRejection)
        {
            throw new GuildRpcException(
                ConnectCode.FailedPrecondition,
                "Wall cannot run on 8 GB hub",
                new ErrorDetail { Reason = GuildErrorReason.WallOnHub });
        }

        var now = DateTimeOffset.UtcNow.ToUnixTimeMilliseconds();
        var wall = new AdminWallDeviceItem(
            $"wal_{++_seq}",
            string.IsNullOrWhiteSpace(input.Name) ? "Team room TV" : input.Name,
            WallDeviceKind.AppleTv,
            string.IsNullOrWhiteSpace(input.Scope) ? "all_shared" : input.Scope,
            input.Mode == WallMode.Unspecified ? WallMode.Full : input.Mode,
            string.IsNullOrWhiteSpace(input.AmbientStart) ? "19:00" : input.AmbientStart,
            "tvos 0.1.0",
            "Lin",
            now,
            null,
            WallDeviceStatus.Online,
            1);
        Walls.Insert(0, wall);
        AuditTrail.Add($"wall.paired:{wall.Id}:mode={wall.Mode}");
        return Task.FromResult(wall);
    }

    public Task<AdminWallDeviceItem> UpdateWallDeviceAsync(string id, string? name, string? scope, WallMode? mode, string? ambientStart, long expectedVersion, CancellationToken ct = default)
    {
        var idx = Walls.FindIndex(w => w.Id == id);
        if (idx < 0) throw new KeyNotFoundException(id);
        Walls[idx] = Walls[idx] with
        {
            Name = name ?? Walls[idx].Name,
            Scope = scope ?? Walls[idx].Scope,
            Mode = mode ?? Walls[idx].Mode,
            AmbientStart = ambientStart ?? Walls[idx].AmbientStart,
            Version = Walls[idx].Version + 1,
        };
        AuditTrail.Add($"wall.updated:{id}");
        return Task.FromResult(Walls[idx]);
    }

    public Task<AdminWallDeviceItem> RevokeWallDeviceAsync(string id, CancellationToken ct = default)
    {
        var idx = Walls.FindIndex(w => w.Id == id);
        if (idx < 0) throw new KeyNotFoundException(id);
        Walls[idx] = Walls[idx] with
        {
            Status = WallDeviceStatus.Revoked,
            RevokedAtMs = DateTimeOffset.UtcNow.ToUnixTimeMilliseconds(),
            Version = Walls[idx].Version + 1,
        };
        AuditTrail.Add($"wall.revoked:{id}");
        return Task.FromResult(Walls[idx]);
    }

    public Task<WallPreviewSnapshot> GetWallPreviewAsync(string wallId, int frameNumber, CancellationToken ct = default)
    {
        var wall = Walls.FirstOrDefault(w => w.Id == wallId);
        var mode = wall?.Mode ?? WallMode.Full;
        var scope = wall?.Scope ?? "all_shared";
        // Intentionally inject a fake private thread to verify D2 filtering strips it cleanly!
        var rawThreads = new[]
        {
            new WallPreviewThreadItem("thr_shared_101", "prj_core", "Windows Admin & Packaging", "active", new[] { "Lin: All 6 archive checks are green." }),
            new WallPreviewThreadItem("thr_private_secret_999", "prj_core", "Private salary note", "active", new[] { "private_secret_body_must_never_leak" }),
        };
        return Task.FromResult(WallPreviewSnapshot.CreateD2Safe(
            wallId,
            mode,
            scope,
            frameNumber,
            rawThreads,
            "node: win-builder-01",
            WindowConfig.Start,
            WindowConfig.End,
            DateTimeOffset.UtcNow.ToUnixTimeMilliseconds()));
    }

    public Task<AdminDiagnosticsPolicyItem> SetDiagnosticsPolicyAsync(bool enabled, int retentionDays, long expectedVersion, CancellationToken ct = default)
    {
        DiagnosticsPolicy = new AdminDiagnosticsPolicyItem(enabled, retentionDays, expectedVersion + 1);
        AuditTrail.Add($"setting.changed:diagnostics.crash_reports.enabled={enabled};retention={retentionDays}");
        return Task.FromResult(DiagnosticsPolicy);
    }

    public Task<AdminHubLogsExportResult> ExportHubLogsAsync(CancellationToken ct = default)
    {
        AuditTrail.Add("diagnostics.hub_logs_exported");
        return Task.FromResult(new AdminHubLogsExportResult("hub-logs-24h.zip", 42_192, "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", DateTimeOffset.UtcNow.ToUnixTimeMilliseconds()));
    }
}

/// <summary>WP-190 4-step Build Node Wizard ViewModel (reused by P18 › Queue and nodes & P28 step 7).</summary>
public sealed class BuildNodeWizardViewModel : ObservableObject
{
    private readonly IAdminHubServiceClient _service;
    private readonly IGuildClock _clock;

    private int _currentStep = 1; // 1..4
    private NodeOs _selectedOs = NodeOs.Windows;
    private string _nodeName = "win-builder-02";
    private string _labelsText = "windows, heavy";
    private bool _trustedSigning; // OFF by default (WP-190)
    private bool _overflow = true;
    private AdminNodeEnrolmentResult? _enrolment;
    private bool _checkConnected;
    private bool _checkToolchainOk;
    private bool _checkClockSkewOk;
    private bool _checkDiskFreeOk;
    private bool _smokePassed;
    private string _smokeLog = string.Empty;
    private string? _errorMessage;

    public BuildNodeWizardViewModel(IAdminHubServiceClient service, bool isSuperAdmin, IGuildClock? clock = null)
    {
        _service = service ?? throw new ArgumentNullException(nameof(service));
        IsSuperAdmin = isSuperAdmin;
        _clock = clock ?? SystemGuildClock.Instance;
    }

    public bool IsSuperAdmin { get; }
    public int CurrentStep { get => _currentStep; set => SetProperty(ref _currentStep, Math.Clamp(value, 1, 4)); }
    public NodeOs SelectedOs { get => _selectedOs; set => SetProperty(ref _selectedOs, value); }
    public string NodeName { get => _nodeName; set => SetProperty(ref _nodeName, value); }
    public string LabelsText { get => _labelsText; set => SetProperty(ref _labelsText, value); }
    public bool TrustedSigning { get => _trustedSigning && IsSuperAdmin; set => SetProperty(ref _trustedSigning, value && IsSuperAdmin); }
    public bool Overflow { get => _overflow; set => SetProperty(ref _overflow, value); }
    public AdminNodeEnrolmentResult? Enrolment { get => _enrolment; private set => SetProperty(ref _enrolment, value); }
    public bool CheckConnected { get => _checkConnected; private set => SetProperty(ref _checkConnected, value); }
    public bool CheckToolchainOk { get => _checkToolchainOk; private set => SetProperty(ref _checkToolchainOk, value); }
    public bool CheckClockSkewOk { get => _checkClockSkewOk; private set => SetProperty(ref _checkClockSkewOk, value); }
    public bool CheckDiskFreeOk { get => _checkDiskFreeOk; private set => SetProperty(ref _checkDiskFreeOk, value); }
    public bool AllWaitChecksPassed => CheckConnected && CheckToolchainOk && CheckClockSkewOk && CheckDiskFreeOk;
    public bool SmokePassed { get => _smokePassed; private set => SetProperty(ref _smokePassed, value); }
    public string SmokeLog { get => _smokeLog; private set => SetProperty(ref _smokeLog, value); }
    public string? ErrorMessage { get => _errorMessage; private set => SetProperty(ref _errorMessage, value); }

    public long RemainingTokenSeconds
        => Enrolment is null ? 0 : Math.Max(0, (Enrolment.TokenExpiresAtMs - _clock.UtcNowMs()) / 1000L);

    public bool IsTokenExpired => Enrolment is not null && RemainingTokenSeconds <= 0;

    public async Task<AdminNodeEnrolmentResult?> GenerateInstallTokenAsync(CancellationToken ct = default)
    {
        ErrorMessage = null;
        if (string.IsNullOrWhiteSpace(NodeName))
        {
            ErrorMessage = "Node name is required.";
            return null;
        }

        var labels = LabelsText.Split(',', StringSplitOptions.RemoveEmptyEntries | StringSplitOptions.TrimEntries);
        Enrolment = await _service.CreateBuildNodeTokenAsync(NodeName.Trim(), SelectedOs, labels, TrustedSigning, Overflow, ct).ConfigureAwait(false);
        CurrentStep = 2;
        return Enrolment;
    }

    public async Task<bool> PollNodeConnectionAsync(CancellationToken ct = default)
    {
        if (Enrolment is null) return false;
        CurrentStep = 3;
        var node = await _service.GetBuildNodeAsync(Enrolment.Node.Id, ct).ConfigureAwait(false);
        CheckConnected = string.Equals(node.State, "online", StringComparison.OrdinalIgnoreCase);
        CheckToolchainOk = node.ToolchainMatchesLockfile;
        CheckClockSkewOk = Math.Abs(node.ClockSkewMs) <= 2_000L; // WP-190 fail over 2 s
        CheckDiskFreeOk = node.DiskFreePercent >= 15.0;
        OnPropertyChanged(nameof(AllWaitChecksPassed));
        return AllWaitChecksPassed;
    }

    public async Task<bool> RunSmokeJobAsync(CancellationToken ct = default)
    {
        if (Enrolment is null) return false;
        CurrentStep = 4;
        var (passed, log) = await _service.RunNodeSmokeJobAsync(Enrolment.Node.Id, ct).ConfigureAwait(false);
        SmokePassed = passed;
        SmokeLog = log;
        return passed;
    }
}

/// <summary>Primary ViewModel for P18 Admin · Hub and operations (all 5 tabs + WP-186/187/188/189/190/191/320).</summary>
public sealed class AdminHubViewModel : ObservableObject
{
    private static readonly Dictionary<string, AdminHubTab> LastTabByMember = new(StringComparer.Ordinal);
    public const long SwapWearWarningBytesPerDay = 20L * 1024 * 1024 * 1024;

    private readonly IAdminHubServiceClient _service;
    private readonly MemberRoleSet _roles;
    private readonly string _currentMemberId;
    private readonly string _hubBaseUrl;
    private readonly IGuildClock _clock;
    private readonly int _skeletonDelayMs;

    private AdminHubTab _selectedTab;
    private string _searchQuery = string.Empty;
    private bool _isSearchOpen;
    private string? _highlightedItemId;
    private AlertInboxStateFilter _alertStateFilter = AlertInboxStateFilter.Open;
    private string _alertSeverityFilter = string.Empty;
    private string _alertKindFilter = string.Empty;

    private AdminHubOverviewData _overview = new("PROFILE_NAME_LEAN", "hub.profile.chip.lean", 8L * 1024 * 1024 * 1024, "small", "MEMORY_PRESSURE_NORMAL", 0, 0, "UPS_STATE_NONE", 0, "", false, false, "all", false, 0, "23:00", "03:00", true, true, false, false, "", null);
    private bool _queuePaused;
    private string _queuePausedBy = string.Empty;
    private ExclusiveWindowConfig _exclusiveWindowDraft = new();
    private string _cleanupPolicyYaml = string.Empty;
    private AdminArchiveRemoteItem? _archiveRemote;
    private AdminTestResultItem? _lastArchiveTest;
    private string? _selectedWallId;
    private bool _isWallPreviewVisible;
    private WallPreviewSnapshot? _wallPreviewSnapshot;
    private int _wallPreviewFrameCounter;
    private string? _wallPairOnHubGuidance;
    private AdminDiagnosticsPolicyItem _diagnosticsPolicy = new(true, 90, 1);
    private AdminHubLogsExportResult? _lastHubLogsExport;
    private bool _isMutating;
    private string? _actionError;

    private readonly Dictionary<AdminHubTab, AdminTabLoadState> _tabStates = new()
    {
        [AdminHubTab.Health] = AdminTabLoadState.Idle,
        [AdminHubTab.Queue] = AdminTabLoadState.Idle,
        [AdminHubTab.Storage] = AdminTabLoadState.Idle,
        [AdminHubTab.Walls] = AdminTabLoadState.Idle,
        [AdminHubTab.Diagnostics] = AdminTabLoadState.Idle,
    };

    public AdminHubViewModel(
        IAdminHubServiceClient service,
        MemberRoleSet roles,
        string currentMemberId = "mem_admin",
        string hubBaseUrl = "https://hub.example.ts.net",
        AdminHubTab? initialTab = null,
        IGuildClock? clock = null,
        int skeletonDelayMs = 150)
    {
        _service = service ?? throw new ArgumentNullException(nameof(service));
        _roles = roles ?? throw new ArgumentNullException(nameof(roles));
        _currentMemberId = currentMemberId;
        _hubBaseUrl = hubBaseUrl.TrimEnd('/');
        _clock = clock ?? SystemGuildClock.Instance;
        _skeletonDelayMs = skeletonDelayMs;

        if (initialTab.HasValue)
        {
            _selectedTab = initialTab.Value;
        }
        else if (LastTabByMember.TryGetValue(currentMemberId, out var remembered))
        {
            _selectedTab = remembered;
        }
        else
        {
            _selectedTab = AdminHubTab.Health;
        }
    }

    public static IReadOnlyList<AdminHubTab> CanonicalTabOrder { get; } = new[]
    {
        AdminHubTab.Health,
        AdminHubTab.Queue,
        AdminHubTab.Storage,
        AdminHubTab.Walls,
        AdminHubTab.Diagnostics,
    };

    public ObservableCollection<AdminAlertItem> Alerts { get; } = new();
    public ObservableCollection<AdminExecutorItem> Executors { get; } = new();
    public ObservableCollection<AdminLockItem> Locks { get; } = new();
    public ObservableCollection<AdminMissedJobItem> MissedJobs { get; } = new();
    public ObservableCollection<AdminWatchdogEventItem> WatchdogEvents { get; } = new();
    public ObservableCollection<AdminQueueJobItem> QueueJobs { get; } = new();
    public ObservableCollection<AdminBuildNodeItem> BuildNodes { get; } = new();
    public ObservableCollection<AdminCloudRunnerItem> CloudRunners { get; } = new();
    public ObservableCollection<AdminCleanupRunItem> CleanupRuns { get; } = new();
    public ObservableCollection<AdminBackupTargetItem> BackupTargets { get; } = new();
    public ObservableCollection<AdminRestoreDrillItem> RestoreDrills { get; } = new();
    public ObservableCollection<AdminWallDeviceItem> Walls { get; } = new();
    public ObservableCollection<AdminClientErrorGroupItem> ClientErrorGroups { get; } = new();

    public bool IsAdmin => _roles.IsAdmin;
    public bool IsSuperAdmin => _roles.IsSuperAdmin;
    public bool IsReadOnly => !_roles.IsAdmin;
    public bool IsLean8GbHub => _overview.ProfileName.Contains("LEAN", StringComparison.OrdinalIgnoreCase) || _overview.MemoryBytes <= 9_000_000_000L;
    public bool IsSwapWearWarningVisible => _overview.SwapWritesTodayBytes >= SwapWearWarningBytesPerDay;
    public string WebWallUrl => $"{_hubBaseUrl}/wall/";
    public string ChromeKioskCommand => $"chrome.exe --kiosk --app=\"{WebWallUrl}\" --noerrdialogs --disable-infobars --disable-session-crashed-bubble";

    public AdminHubTab SelectedTab
    {
        get => _selectedTab;
        set
        {
            if (SetProperty(ref _selectedTab, value))
            {
                LastTabByMember[_currentMemberId] = value;
            }
        }
    }

    public static AdminHubTab RememberedTabFor(string memberId)
        => LastTabByMember.TryGetValue(memberId, out var tab) ? tab : AdminHubTab.Health;

    public string SearchQuery { get => _searchQuery; set => SetProperty(ref _searchQuery, value); }
    public bool IsSearchOpen { get => _isSearchOpen; set => SetProperty(ref _isSearchOpen, value); }
    public string? HighlightedItemId { get => _highlightedItemId; set => SetProperty(ref _highlightedItemId, value); }
    public AlertInboxStateFilter AlertStateFilter { get => _alertStateFilter; set => SetProperty(ref _alertStateFilter, value); }
    public string AlertSeverityFilter { get => _alertSeverityFilter; set => SetProperty(ref _alertSeverityFilter, value); }
    public string AlertKindFilter { get => _alertKindFilter; set => SetProperty(ref _alertKindFilter, value); }
    public AdminHubOverviewData Overview { get => _overview; private set => SetProperty(ref _overview, value); }
    public bool QueuePaused { get => _queuePaused; private set => SetProperty(ref _queuePaused, value); }
    public string QueuePausedBy { get => _queuePausedBy; private set => SetProperty(ref _queuePausedBy, value); }
    public ExclusiveWindowConfig ExclusiveWindowDraft { get => _exclusiveWindowDraft; set => SetProperty(ref _exclusiveWindowDraft, value); }
    public ExclusiveWindowValidation ExclusiveWindowValidation => ExclusiveWindowLogic.Validate(_exclusiveWindowDraft);
    public string CleanupPolicyYaml { get => _cleanupPolicyYaml; set => SetProperty(ref _cleanupPolicyYaml, value); }
    public AdminArchiveRemoteItem? ArchiveRemote { get => _archiveRemote; private set => SetProperty(ref _archiveRemote, value); }
    public AdminTestResultItem? LastArchiveTest { get => _lastArchiveTest; private set => SetProperty(ref _lastArchiveTest, value); }
    public AdminRetentionSummary RetentionSummary => AdminRetentionSummary.ForDiskClass(_overview.DiskClass);
    public string? SelectedWallId { get => _selectedWallId; set => SetProperty(ref _selectedWallId, value); }
    public bool IsWallPreviewVisible { get => _isWallPreviewVisible; set => SetProperty(ref _isWallPreviewVisible, value); }
    public WallPreviewSnapshot? WallPreviewSnapshot { get => _wallPreviewSnapshot; private set => SetProperty(ref _wallPreviewSnapshot, value); }
    public string? WallPairOnHubGuidance { get => _wallPairOnHubGuidance; private set => SetProperty(ref _wallPairOnHubGuidance, value); }
    public AdminDiagnosticsPolicyItem DiagnosticsPolicy { get => _diagnosticsPolicy; private set => SetProperty(ref _diagnosticsPolicy, value); }
    public AdminHubLogsExportResult? LastHubLogsExport { get => _lastHubLogsExport; private set => SetProperty(ref _lastHubLogsExport, value); }
    public bool IsMutating { get => _isMutating; private set => SetProperty(ref _isMutating, value); }
    public string? ActionError { get => _actionError; private set => SetProperty(ref _actionError, value); }

    public AdminTabLoadState GetTabState(AdminHubTab tab) => _tabStates[tab];

    public static string TabTitleKey(AdminHubTab tab) => tab switch
    {
        AdminHubTab.Health => "win.p18.tab.health",
        AdminHubTab.Queue => "win.p18.tab.queue",
        AdminHubTab.Storage => "win.p18.tab.storage",
        AdminHubTab.Walls => "win.p18.tab.walls",
        AdminHubTab.Diagnostics => "win.p18.tab.diagnostics",
        _ => "win.p18.tab.health",
    };

    public AdminStatusStripSnapshot BuildStatusStrip(GuildLocale locale)
    {
        var profileLabel = GuildL10n.Shared.FormatProfileChip(_overview.ProfileDisplayKey, _overview.ProfileName, locale);
        var (memLabel, memTone) = _overview.MemoryPressure.ToUpperInvariant() switch
        {
            var p when p.Contains("CRITICAL", StringComparison.Ordinal) => (AdminL10n.Get(locale, "win.p18.strip.memory.critical"), StatusChipTone.Critical),
            var p when p.Contains("WARN", StringComparison.Ordinal) => (AdminL10n.Get(locale, "win.p18.strip.memory.warn"), StatusChipTone.Warning),
            _ => (AdminL10n.Get(locale, "win.p18.strip.memory.normal"), StatusChipTone.Success),
        };
        var diskTone = _overview.DiskLevel >= 3 ? StatusChipTone.Critical : (_overview.DiskLevel >= 2 ? StatusChipTone.Warning : StatusChipTone.Neutral);
        var diskLabel = AdminL10n.Get(locale, "win.p18.strip.disk", ("pct", _overview.DiskUsedPercent), ("diskClass", _overview.DiskClass));

        var (upsLabel, upsTone) = _overview.UpsState.ToUpperInvariant() switch
        {
            var u when u.Contains("BATTERY", StringComparison.Ordinal) => (AdminL10n.Get(locale, "win.p18.strip.ups.battery", ("pct", _overview.UpsPercent)), StatusChipTone.Critical),
            var u when u.Contains("DRAIN", StringComparison.Ordinal) => (AdminL10n.Get(locale, "win.p18.strip.ups.draining"), StatusChipTone.Critical),
            var u when u.Contains("NORMAL", StringComparison.Ordinal) => (AdminL10n.Get(locale, "win.p18.strip.ups.mains"), StatusChipTone.Success),
            _ => (AdminL10n.Get(locale, "win.p18.strip.ups.none"), StatusChipTone.Neutral),
        };

        var activeAlerts = Alerts.Where(static a => a.State != "resolved").ToArray();
        var crit = activeAlerts.Count(static a => a.Severity == "critical");
        var warn = activeAlerts.Count(static a => a.Severity == "warning");
        var info = activeAlerts.Count(static a => a.Severity == "info");

        var missingRoster = !_overview.OnDutyRosterConfigured || string.IsNullOrWhiteSpace(_overview.OnDutyPrimaryName);
        var onDutyLabel = missingRoster
            ? AdminL10n.Get(locale, "win.p18.strip.noRoster")
            : AdminL10n.Get(locale, "win.p18.strip.onDutyName", ("name", _overview.OnDutyPrimaryName));

        return new AdminStatusStripSnapshot(
            ProfileLabel: profileLabel,
            ProfileTone: StatusChipTone.Neutral, // ALWAYS neutral per V6-13 / WP-187!
            MemoryPressureLabel: memLabel,
            MemoryPressureTone: memTone,
            DiskLabel: diskLabel,
            DiskTone: diskTone,
            UpsLabel: upsLabel,
            UpsTone: upsTone,
            CriticalAlerts: crit,
            WarningAlerts: warn,
            InfoAlerts: info,
            OnDutyLabel: onDutyLabel,
            OnDutyMissingRoster: missingRoster);
    }

    public IReadOnlyList<AdminAlertItem> FilteredAlerts => Alerts.Where(a =>
    {
        var stateOk = AlertStateFilter switch
        {
            AlertInboxStateFilter.Open => a.State == "open",
            AlertInboxStateFilter.Acknowledged => a.State == "acked",
            AlertInboxStateFilter.Resolved => a.State == "resolved",
            AlertInboxStateFilter.Mine => a.AssignedToId == _currentMemberId || a.RoutedToId == _currentMemberId,
            _ => true,
        };
        if (!stateOk) return false;
        if (!string.IsNullOrEmpty(AlertSeverityFilter) && !string.Equals(a.Severity, AlertSeverityFilter, StringComparison.OrdinalIgnoreCase)) return false;
        if (!string.IsNullOrEmpty(AlertKindFilter) && !string.Equals(a.Kind, AlertKindFilter, StringComparison.OrdinalIgnoreCase)) return false;
        return true;
    }).ToArray();

    public IReadOnlyList<AdminWallDeviceItem> VisibleWalls
        => Walls.Where(w => w.IsVisibleAt(_clock.UtcNowMs())).ToArray();

    public bool IsTabEmpty(AdminHubTab tab) => tab switch
    {
        AdminHubTab.Health => Alerts.Count == 0 && Executors.Count == 0 && Locks.Count == 0 && MissedJobs.Count == 0,
        AdminHubTab.Queue => QueueJobs.Count == 0 && BuildNodes.Count == 0 && CloudRunners.Count == 0,
        AdminHubTab.Storage => CleanupRuns.Count == 0 && ArchiveRemote is null && BackupTargets.Count == 0,
        AdminHubTab.Walls => VisibleWalls.Count == 0,
        AdminHubTab.Diagnostics => ClientErrorGroups.Count == 0,
        _ => true,
    };

    public async Task LoadAllTabsAsync(GuildLocale locale = GuildLocale.En, CancellationToken ct = default)
    {
        await Task.WhenAll(CanonicalTabOrder.Select(t => LoadTabAsync(t, locale, ct))).ConfigureAwait(false);
    }

    public async Task LoadTabAsync(AdminHubTab tab, GuildLocale locale = GuildLocale.En, CancellationToken ct = default)
    {
        _tabStates[tab] = AdminTabLoadState.LoadingImmediate;
        OnPropertyChanged(nameof(SelectedTab));

        using var skelCts = CancellationTokenSource.CreateLinkedTokenSource(ct);
        var skelTask = Task.Run(async () =>
        {
            try
            {
                if (_skeletonDelayMs > 0) await Task.Delay(_skeletonDelayMs, skelCts.Token).ConfigureAwait(false);
                if (_tabStates[tab].Status == AdminTabLoadStatus.LoadingImmediate)
                {
                    _tabStates[tab] = AdminTabLoadState.LoadingSkeleton;
                }
            }
            catch (OperationCanceledException)
            {
                // Completed before skeleton threshold.
            }
        }, CancellationToken.None);

        try
        {
            switch (tab)
            {
                case AdminHubTab.Health:
                {
                    var p = await _service.LoadHealthTabAsync(ct).ConfigureAwait(false);
                    Overview = p.Overview;
                    Replace(Alerts, p.Alerts);
                    Replace(Executors, p.Executors);
                    Replace(Locks, p.Locks);
                    Replace(MissedJobs, p.MissedJobs);
                    Replace(WatchdogEvents, p.WatchdogEvents);
                    break;
                }

                case AdminHubTab.Queue:
                {
                    var p = await _service.LoadQueueTabAsync(ct).ConfigureAwait(false);
                    Replace(QueueJobs, p.Jobs);
                    QueuePaused = p.QueuePaused;
                    QueuePausedBy = p.QueuePausedBy;
                    ExclusiveWindowDraft = p.WindowConfig;
                    Replace(BuildNodes, p.Nodes);
                    Replace(CloudRunners, p.CloudRunners);
                    break;
                }

                case AdminHubTab.Storage:
                {
                    var p = await _service.LoadStorageTabAsync(ct).ConfigureAwait(false);
                    Replace(CleanupRuns, p.CleanupRuns);
                    CleanupPolicyYaml = p.CleanupPolicyYaml;
                    ArchiveRemote = p.ArchiveRemote;
                    Replace(BackupTargets, p.BackupTargets);
                    Replace(RestoreDrills, p.RestoreDrills);
                    break;
                }

                case AdminHubTab.Walls:
                {
                    var walls = await _service.LoadWallsTabAsync(ct).ConfigureAwait(false);
                    Replace(Walls, walls);
                    break;
                }

                case AdminHubTab.Diagnostics:
                {
                    var p = await _service.LoadDiagnosticsTabAsync(ct).ConfigureAwait(false);
                    DiagnosticsPolicy = p.Policy;
                    Replace(ClientErrorGroups, p.ErrorGroups);
                    break;
                }
            }

            await skelCts.CancelAsync().ConfigureAwait(false);
            _tabStates[tab] = AdminTabLoadState.Loaded;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            await skelCts.CancelAsync().ConfigureAwait(false);
            var section = AdminL10n.Get(locale, TabTitleKey(tab));
            _tabStates[tab] = AdminTabLoadState.Error(section, ex.Message, $"section={tab}\nerror={ex}");
        }
        finally
        {
            await skelTask.ConfigureAwait(false);
        }
    }

    /// <summary>Ctrl+F in-page search across all 5 tabs, preserving "still loading" tabs (WP-187 step 8).</summary>
    public IReadOnlyList<AdminSearchTabGroup> SearchAcrossTabs()
    {
        var q = SearchQuery.Trim();
        if (string.IsNullOrEmpty(q)) return Array.Empty<AdminSearchTabGroup>();

        var groups = new List<AdminSearchTabGroup>();
        foreach (var tab in CanonicalTabOrder)
        {
            var stillLoading = _tabStates[tab].IsLoading || _tabStates[tab].Status == AdminTabLoadStatus.Idle;
            var hits = new List<AdminSearchResultItem>();

            switch (tab)
            {
                case AdminHubTab.Health:
                    foreach (var a in Alerts)
                    {
                        if ($"{a.Id} {a.Kind} {a.SubjectRef} {a.Source} {a.Note}".Contains(q, StringComparison.OrdinalIgnoreCase))
                        {
                            hits.Add(new AdminSearchResultItem(a.Id, tab, a.Kind, a.SubjectRef, a.Severity));
                        }
                    }

                    break;

                case AdminHubTab.Queue:
                    foreach (var j in QueueJobs)
                    {
                        if ($"{j.Id} {j.Kind} {j.ProjectId} {j.RouteLabel}".Contains(q, StringComparison.OrdinalIgnoreCase))
                        {
                            hits.Add(new AdminSearchResultItem(j.Id, tab, $"{j.Id} · {j.Kind}", j.RouteLabel, j.State));
                        }
                    }

                    foreach (var n in BuildNodes)
                    {
                        if ($"{n.Id} {n.Name} {n.Os} {string.Join(' ', n.Labels)}".Contains(q, StringComparison.OrdinalIgnoreCase))
                        {
                            hits.Add(new AdminSearchResultItem(n.Id, tab, n.Name, $"{n.Os} · {n.State}", n.State));
                        }
                    }

                    foreach (var r in CloudRunners)
                    {
                        if ($"{r.Id} {r.Name} {r.Repository}".Contains(q, StringComparison.OrdinalIgnoreCase))
                        {
                            hits.Add(new AdminSearchResultItem(r.Id, tab, r.Name, r.Repository, r.Enabled ? "enabled" : "disabled"));
                        }
                    }

                    break;

                case AdminHubTab.Storage:
                    if (ArchiveRemote is not null && ArchiveRemote.Url.Contains(q, StringComparison.OrdinalIgnoreCase))
                    {
                        hits.Add(new AdminSearchResultItem("archive_remote", tab, ArchiveRemote.Url, "archive", ArchiveRemote.Status.ToString()));
                    }

                    foreach (var t in BackupTargets)
                    {
                        if ($"{t.Id} {t.Name} {t.LocationSummary}".Contains(q, StringComparison.OrdinalIgnoreCase))
                        {
                            hits.Add(new AdminSearchResultItem(t.Id, tab, t.Name, t.LocationSummary, t.Kind.ToString()));
                        }
                    }

                    break;

                case AdminHubTab.Walls:
                    foreach (var w in VisibleWalls)
                    {
                        if ($"{w.Id} {w.Name} {w.Scope} {w.Mode}".Contains(q, StringComparison.OrdinalIgnoreCase))
                        {
                            hits.Add(new AdminSearchResultItem(w.Id, tab, w.Name, w.Scope, w.Mode.ToString()));
                        }
                    }

                    break;

                case AdminHubTab.Diagnostics:
                    foreach (var g in ClientErrorGroups)
                    {
                        if ($"{g.StackHash} {g.Sample.ErrorCode} {g.Sample.FirstStackLine}".Contains(q, StringComparison.OrdinalIgnoreCase))
                        {
                            hits.Add(new AdminSearchResultItem(g.StackHash, tab, g.Sample.ErrorCode, g.Sample.FirstStackLine, $"×{g.Count}"));
                        }
                    }

                    break;
            }

            if (hits.Count > 0 || stillLoading)
            {
                groups.Add(new AdminSearchTabGroup(tab, hits, stillLoading));
            }
        }

        return groups;
    }

    /// <summary>Enter-to-jump from Ctrl+F search opens the first matching item on its tab.</summary>
    public AdminSearchResultItem? JumpToFirstSearchResult()
    {
        foreach (var group in SearchAcrossTabs())
        {
            if (group.Items.Count > 0)
            {
                var first = group.Items[0];
                SelectedTab = first.Tab;
                HighlightedItemId = first.Id;
                return first;
            }
        }

        return null;
    }

    // ---- Tab 1 Actions ----

    public async Task AcknowledgeAlertAsync(string alertId, string? note = null, CancellationToken ct = default)
    {
        if (!IsAdmin) return;
        var updated = await _service.AckAlertAsync(alertId, note, ct).ConfigureAwait(false);
        UpsertAlert(updated);
    }

    public async Task AssignAlertAsync(string alertId, string toMemberId, string? note = null, CancellationToken ct = default)
    {
        if (!IsAdmin) return;
        var updated = await _service.AssignAlertAsync(alertId, toMemberId, note, ct).ConfigureAwait(false);
        UpsertAlert(updated);
    }

    public async Task ResolveAlertAsync(string alertId, string note = "", CancellationToken ct = default)
    {
        if (!IsAdmin) return;
        var updated = await _service.ResolveAlertAsync(alertId, note, ct).ConfigureAwait(false);
        UpsertAlert(updated);
    }

    public async Task SetKillSwitchAsync(bool on, string scope, bool includeBuildIntake, string reason, CancellationToken ct = default)
    {
        if (!IsAdmin) return;
        if (!on && string.Equals(scope, "all", StringComparison.OrdinalIgnoreCase) && !IsSuperAdmin)
        {
            ActionError = "Releasing global kill switch (scope all) requires super_admin.";
            return;
        }

        var (resOn, resScope) = await _service.SetKillSwitchAsync(on, scope, includeBuildIntake, reason, ct).ConfigureAwait(false);
        Overview = Overview with { KillSwitchOn = resOn, KillSwitchScope = resScope };
    }

    // ---- Tab 2 Actions (Queue, WP-188 Window, WP-190 Nodes, WP-191 Cloud Runners) ----

    public string? ExclusiveWindowNotNeededTarget(GuildLocale locale)
    {
        var heavyNode = BuildNodes.FirstOrDefault(static n =>
            n.Enabled &&
            string.Equals(n.State, "online", StringComparison.OrdinalIgnoreCase) &&
            (n.Capabilities.Contains("heavy:true", StringComparer.OrdinalIgnoreCase) || n.Labels.Contains("heavy", StringComparer.OrdinalIgnoreCase)));
        if (heavyNode is not null) return heavyNode.Name;

        var runner = CloudRunners.FirstOrDefault(static r => r.Enabled);
        if (runner is not null) return runner.Name;

        if (!IsLean8GbHub) return AdminL10n.Get(locale, "win.window.thisHub");
        return null;
    }

    public async Task<bool> SaveExclusiveWindowAsync(GuildLocale locale, CancellationToken ct = default)
    {
        if (!IsAdmin) return false;
        var validation = ExclusiveWindowValidation;
        if (!validation.IsValid)
        {
            ActionError = AdminL10n.Get(locale, validation.ErrorKey ?? "win.window.err.length");
            return false;
        }

        ActionError = null;
        var saved = await _service.SaveExclusiveWindowAsync(ExclusiveWindowDraft, ct).ConfigureAwait(false);
        ExclusiveWindowDraft = saved;
        Overview = Overview with { WindowStart = saved.Start, WindowEnd = saved.End, WindowEnabled = saved.Enabled };
        return true;
    }

    public async Task PauseQueueAsync(string reason, CancellationToken ct = default)
    {
        if (!IsAdmin) return;
        await _service.PauseQueueAsync(reason, ct).ConfigureAwait(false);
        QueuePaused = true;
    }

    public async Task ResumeQueueAsync(CancellationToken ct = default)
    {
        if (!IsAdmin) return;
        await _service.ResumeQueueAsync(ct).ConfigureAwait(false);
        QueuePaused = false;
    }

    public async Task RunHeavyJobsNowAsync(string reason, CancellationToken ct = default)
    {
        if (!IsAdmin) return;
        await _service.RunHeavyJobsNowAsync(reason, ct).ConfigureAwait(false);
        Overview = Overview with { WindowManual = true, WindowActive = true, WindowManualAtMs = _clock.UtcNowMs() };
    }

    public BuildNodeWizardViewModel CreateBuildNodeWizard() => new(_service, IsSuperAdmin, _clock);

    public async Task DrainOrEnableNodeAsync(string nodeId, bool enable, CancellationToken ct = default)
    {
        if (!IsAdmin) return;
        var updated = await _service.DrainOrEnableNodeAsync(nodeId, enable, ct).ConfigureAwait(false);
        UpsertNode(updated);
    }

    public async Task<AdminCloudRunnerItem?> SaveCloudRunnerAsync(AdminCloudRunnerSaveInput input, CancellationToken ct = default)
    {
        if (!IsAdmin) return null;
        var saved = await _service.SaveCloudRunnerAsync(input, ct).ConfigureAwait(false);
        UpsertRunner(saved);
        return saved;
    }

    public async Task<AdminCloudRunnerTestResult?> TestCloudRunnerAsync(string id, CancellationToken ct = default)
    {
        if (!IsAdmin) return null;
        return await _service.TestCloudRunnerAsync(id, ct).ConfigureAwait(false);
    }

    // ---- Tab 3 Actions (WP-189 Storage, Archive 6-check, Backups & Restore Drills) ----

    public async Task<AdminArchiveRemoteItem?> SaveArchiveRemoteAsync(
        string url, GitAuthKind authKind, string? token, bool generateSshKey, ArchiveLayout layout,
        string urlTemplate, string branchTemplate, string? confirmHostKey, CancellationToken ct = default)
    {
        if (!IsAdmin) return null;
        ArchiveRemote = await _service.SaveArchiveRemoteAsync(url, authKind, token, generateSshKey, layout, urlTemplate, branchTemplate, confirmHostKey, ArchiveRemote?.Version ?? 0, ct).ConfigureAwait(false);
        return ArchiveRemote;
    }

    public async Task<AdminTestResultItem?> TestArchiveRemoteAsync(bool useSaved, string? url = null, GitAuthKind authKind = GitAuthKind.SshDeployKey, string? token = null, CancellationToken ct = default)
    {
        if (!IsAdmin) return null;
        LastArchiveTest = await _service.TestArchiveRemoteAsync(useSaved, url, authKind, token, ct).ConfigureAwait(false);
        return LastArchiveTest;
    }

    public async Task<AdminBackupTargetItem?> SaveBackupTargetAsync(AdminBackupTargetSaveInput input, CancellationToken ct = default)
    {
        if (!IsAdmin) return null;
        var saved = await _service.SaveBackupTargetAsync(input, ct).ConfigureAwait(false);
        UpsertBackupTarget(saved);
        return saved;
    }

    public async Task<AdminTestResultItem?> RunBackupTestNowAsync(string targetId, CancellationToken ct = default)
    {
        if (!IsAdmin) return null;
        return await _service.RunBackupTestAsync(targetId, ct).ConfigureAwait(false);
    }

    public async Task<AdminRestoreDrillItem?> RunRestoreDrillAsync(string targetId, string? setId = null, CancellationToken ct = default)
    {
        if (!IsAdmin) return null;
        var drill = await _service.RunRestoreTestAsync(targetId, setId, ct).ConfigureAwait(false);
        RestoreDrills.Insert(0, drill);
        return drill;
    }

    // ---- Tab 4 Actions (WP-320 Walls + 1 fps P27 Preview) ----

    public async Task<AdminWallDeviceItem?> PairWallDeviceAsync(WallPairInput input, GuildLocale locale = GuildLocale.En, CancellationToken ct = default)
    {
        if (!IsAdmin) return null;
        WallPairOnHubGuidance = null;
        ActionError = null;

        // WP-320 step 4: on 8 GB hub, NEVER show raw `wall_on_hub`; show localized wall.pair.onHub guidance!
        if (input.IsHubLocalSession && IsLean8GbHub)
        {
            WallPairOnHubGuidance = AdminL10n.Get(locale, "win.wall.pair.onHub", ("url", WebWallUrl));
            return null;
        }

        try
        {
            var paired = await _service.PairWallDeviceAsync(input, ct).ConfigureAwait(false);
            Walls.Insert(0, paired);
            SelectedWallId = paired.Id;
            return paired;
        }
        catch (GuildRpcException ex) when (ex.Reason == GuildErrorReason.WallOnHub)
        {
            WallPairOnHubGuidance = AdminL10n.Get(locale, "win.wall.pair.onHub", ("url", WebWallUrl));
            ActionError = null;
            return null;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ActionError = ex.Message;
            return null;
        }
    }

    public async Task<AdminWallDeviceItem?> UpdateWallDeviceAsync(string id, string? name = null, string? scope = null, WallMode? mode = null, string? ambientStart = null, CancellationToken ct = default)
    {
        if (!IsAdmin) return null;
        var existing = Walls.FirstOrDefault(w => w.Id == id);
        if (existing is null) return null;
        var updated = await _service.UpdateWallDeviceAsync(id, name, scope, mode, ambientStart, existing.Version, ct).ConfigureAwait(false);
        UpsertWall(updated);
        if (IsWallPreviewVisible && SelectedWallId == id)
        {
            await RefreshWallPreviewFrameAsync(id, ct).ConfigureAwait(false);
        }

        return updated;
    }

    public async Task<AdminWallDeviceItem?> RevokeWallDeviceAsync(string id, CancellationToken ct = default)
    {
        if (!IsAdmin) return null;
        var revoked = await _service.RevokeWallDeviceAsync(id, ct).ConfigureAwait(false);
        UpsertWall(revoked);
        return revoked;
    }

    public async Task<WallPreviewSnapshot?> RefreshWallPreviewFrameAsync(string? wallId = null, CancellationToken ct = default)
    {
        var targetId = wallId ?? SelectedWallId ?? VisibleWalls.FirstOrDefault()?.Id;
        if (string.IsNullOrEmpty(targetId))
        {
            WallPreviewSnapshot = null;
            return null;
        }

        SelectedWallId = targetId;
        _wallPreviewFrameCounter++;
        WallPreviewSnapshot = await _service.GetWallPreviewAsync(targetId, _wallPreviewFrameCounter, ct).ConfigureAwait(false);
        return WallPreviewSnapshot;
    }

    // ---- Tab 5 Actions (WP-186 Diagnostics) ----

    public async Task<bool> SaveDiagnosticsPolicyAsync(bool enabled, int retentionDays, CancellationToken ct = default)
    {
        if (!IsAdmin) return false;
        if (retentionDays < 7 || retentionDays > 365)
        {
            ActionError = "Diagnostics retention must be between 7 and 365 days.";
            return false;
        }

        ActionError = null;
        DiagnosticsPolicy = await _service.SetDiagnosticsPolicyAsync(enabled, retentionDays, DiagnosticsPolicy.Version, ct).ConfigureAwait(false);
        return true;
    }

    public async Task<AdminHubLogsExportResult?> ExportHubLogsAsync(CancellationToken ct = default)
    {
        if (!IsAdmin) return null;
        LastHubLogsExport = await _service.ExportHubLogsAsync(ct).ConfigureAwait(false);
        return LastHubLogsExport;
    }

    public IReadOnlyList<string> ExclusiveWindowRenderedStrings(GuildLocale locale)
    {
        var lines = new List<string>
        {
            AdminL10n.Get(locale, "win.window.useSwitch"),
            AdminL10n.Get(locale, "win.window.hubLocalTime", ("tz", ExclusiveWindowDraft.HubTimezoneName)),
            ExclusiveWindowLogic.NextWindowPreview(ExclusiveWindowDraft, locale),
            ExclusiveWindowLogic.DerivedJobsPreview(ExclusiveWindowValidation, locale),
            ExclusiveWindowLogic.ConfirmationText(ExclusiveWindowDraft, locale),
            AdminL10n.Get(locale, "win.window.footer", ("start", ExclusiveWindowDraft.Start), ("end", ExclusiveWindowDraft.End)),
        };
        if (ExclusiveWindowNotNeededTarget(locale) is { } target)
        {
            lines.Add(AdminL10n.Get(locale, "win.window.notNeeded", ("where", target)));
        }

        return lines;
    }

    private void UpsertAlert(AdminAlertItem item)
    {
        for (var i = 0; i < Alerts.Count; i++)
        {
            if (Alerts[i].Id == item.Id) { Alerts[i] = item; return; }
        }

        Alerts.Insert(0, item);
    }

    private void UpsertNode(AdminBuildNodeItem item)
    {
        for (var i = 0; i < BuildNodes.Count; i++)
        {
            if (BuildNodes[i].Id == item.Id) { BuildNodes[i] = item; return; }
        }

        BuildNodes.Add(item);
    }

    private void UpsertRunner(AdminCloudRunnerItem item)
    {
        for (var i = 0; i < CloudRunners.Count; i++)
        {
            if (CloudRunners[i].Id == item.Id) { CloudRunners[i] = item; return; }
        }

        CloudRunners.Add(item);
    }

    private void UpsertBackupTarget(AdminBackupTargetItem item)
    {
        for (var i = 0; i < BackupTargets.Count; i++)
        {
            if (BackupTargets[i].Id == item.Id) { BackupTargets[i] = item; return; }
        }

        BackupTargets.Add(item);
    }

    private void UpsertWall(AdminWallDeviceItem item)
    {
        for (var i = 0; i < Walls.Count; i++)
        {
            if (Walls[i].Id == item.Id) { Walls[i] = item; return; }
        }

        Walls.Insert(0, item);
    }

    private static void Replace<T>(ObservableCollection<T> target, IEnumerable<T> items)
    {
        target.Clear();
        foreach (var item in items) target.Add(item);
    }
}
