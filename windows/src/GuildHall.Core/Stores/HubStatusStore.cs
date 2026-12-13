// Global Header Hub Status Store & V6 Dynamic Window Formatter
// (Dev Plan §2.4, §2.7, §7.13, §8.1; Master Plan C2, R48, V6-13, V6-14; WP-150/WP-151/WP-196).
//
// Rules:
// - Hidden when healthy (zero reserved header width).
// - Synthesizes DEGRADED_KIND_HUB_UNREACHABLE once disconnected/reconnecting > 10 s.
// - Priority order: hub_unreachable > on_battery > memory_pressure > disk_low > queue_paused > window_active.
// - window_active is hidden for non-admin members unless affects_me contains window_active (§7.13).
// - Profile chip on 8 GB hub reads "8 GB baseline" / "8 GB 基准" with Neutral tone (never warning).
// - NEVER hardcodes exclusive-window clock times — always formats dynamic {start}, {end}, {countdown}.

using System.Collections.Immutable;
using CommunityToolkit.Mvvm.ComponentModel;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.L10n;
using GuildHall.Core.Net;
using GuildHall.Core.State.Reducers;

namespace GuildHall.Core.Stores;

/// <summary>Localized detail block for one active degraded reason in the Hub Status flyout.</summary>
public sealed record HubStatusReasonDetail(
    string Kind,
    string Title,
    string Body,
    string Duration,
    string Action,
    StatusChipTone Tone,
    string IconKey);

/// <summary>Projected global header indicator view model for <c>HubStatusIndicator</c>.</summary>
public sealed record HubStatusIndicatorModel(
    bool Visible,
    string PrimaryKind,
    string ChipText,
    string? ExtraBadgeText,
    string AccessibilityLabel,
    StatusChipTone Tone,
    string IconKey,
    IReadOnlyList<HubStatusReasonDetail> Reasons);

/// <summary>
/// Single per-process Hub Status store combining <c>HubStatus</c> stream frames with
/// <see cref="StreamConnectionState"/> and <see cref="ServerOffsetClock"/>.
/// </summary>
public sealed class HubStatusStore : ObservableObject
{
    public const long UnreachableThresholdMs = 10_000;
    public const long PreWindowBannerLeadMs = 30 * 60 * 1_000;

    private HubState _hubState = HubState.Initial();
    private StreamConnectionState _connectionState = new(StreamConnectionStatus.Disconnected);
    private bool _isAdmin;

    public HubStatusStore(ServerOffsetClock? clock = null, GuildL10n? l10n = null)
    {
        Clock = clock ?? new ServerOffsetClock();
        L10n = l10n ?? GuildL10n.Shared;
    }

    public ServerOffsetClock Clock { get; }
    public GuildL10n L10n { get; }

    public HubState HubState
    {
        get => _hubState;
        private set
        {
            if (SetProperty(ref _hubState, value))
            {
                OnPropertyChanged(nameof(CurrentStatus));
                OnPropertyChanged(nameof(IsHealthy));
            }
        }
    }

    public StreamConnectionState ConnectionState
    {
        get => _connectionState;
        private set
        {
            if (SetProperty(ref _connectionState, value))
            {
                OnPropertyChanged(nameof(IsHubReachable));
                OnPropertyChanged(nameof(IsHealthy));
            }
        }
    }

    public bool IsAdmin
    {
        get => _isAdmin;
        set => SetProperty(ref _isAdmin, value);
    }

    public HubStatusState? CurrentStatus => _hubState.Status;
    public bool IsHubReachable => _connectionState.Status == StreamConnectionStatus.Connected;
    public bool IsHealthy => !GetEffectiveIndicator().Visible;

    public void ApplyHubState(HubState state)
    {
        ArgumentNullException.ThrowIfNull(state);
        HubState = state;
    }

    public void ApplyServerFrame(ServerFrame frame)
    {
        ArgumentNullException.ThrowIfNull(frame);
        if (frame.FrameCase == ServerFrame.FrameOneofCase.Welcome)
        {
            Clock.SyncServerTime(frame.Welcome.ServerTime);
            if (frame.Welcome.HubStatus is not null)
            {
                ApplyHubState(HubReducer.Reduce(_hubState, new ServerFrame { HubStatus = frame.Welcome.HubStatus }));
            }

            return;
        }

        if (frame.FrameCase is ServerFrame.FrameOneofCase.HubStatus
            or ServerFrame.FrameOneofCase.Snapshot
            or ServerFrame.FrameOneofCase.Event
            or ServerFrame.FrameOneofCase.Batch
            or ServerFrame.FrameOneofCase.Resync)
        {
            ApplyHubState(HubReducer.Reduce(_hubState, frame));
        }
    }

    public void UpdateConnectionState(StreamConnectionState state)
    {
        ArgumentNullException.ThrowIfNull(state);
        ConnectionState = state;
    }

    /// <summary>Returns true once the stream has been disconnected/reconnecting strictly more than 10 s (§2.4, §7.13).</summary>
    public bool IsUnreachableExceeded(long? nowMs = null)
    {
        if (_connectionState.Status != StreamConnectionStatus.Reconnecting || !_connectionState.DisconnectedSinceMs.HasValue)
        {
            return false;
        }

        var now = nowMs ?? Clock.UtcNowMs();
        return (now - _connectionState.DisconnectedSinceMs.Value) > UnreachableThresholdMs;
    }

    /// <summary>
    /// Computes the effective list of degraded reasons visible to this member, synthesizing
    /// <c>DEGRADED_KIND_HUB_UNREACHABLE</c> after &gt; 10 s offline and filtering
    /// <c>window_active</c> for unaffected non-admins (§7.13).
    /// </summary>
    public ImmutableArray<DegradedReasonState> GetEffectiveReasons(bool? isAdminOverride = null, long? nowMs = null)
    {
        var admin = isAdminOverride ?? _isAdmin;
        var status = _hubState.Status;
        var windowActiveKind = ProtoEnumName.Get(DegradedKind.WindowActive);
        var unreachableKind = ProtoEnumName.Get(DegradedKind.HubUnreachable);

        var raw = new List<DegradedReasonState>();
        if (status is not null)
        {
            foreach (var r in status.Degraded)
            {
                if (r.Kind == windowActiveKind && !admin && !status.AffectsMe.Contains(windowActiveKind, StringComparer.Ordinal))
                {
                    continue;
                }

                raw.Add(r);
            }
        }

        if (IsUnreachableExceeded(nowMs) && !raw.Any(r => r.Kind == unreachableKind))
        {
            var since = _connectionState.DisconnectedSinceMs ?? nowMs ?? Clock.UtcNowMs();
            raw.Add(new DegradedReasonState { Kind = unreachableKind, Since = since });
        }

        var orderedKinds = HubReducer.SortDegradedKinds(raw.Select(static r => r.Kind));
        var result = ImmutableArray.CreateBuilder<DegradedReasonState>(orderedKinds.Length);
        foreach (var kind in orderedKinds)
        {
            var match = raw.FirstOrDefault(r => r.Kind == kind);
            if (match is not null)
            {
                result.Add(match);
            }
        }

        return result.ToImmutable();
    }

    /// <summary>Computes the canonical header indicator state combining server <c>HubStatus</c> + local unreachable detection.</summary>
    public HeaderIndicatorState GetEffectiveIndicator(bool? isAdminOverride = null, long? nowMs = null)
    {
        var reasons = GetEffectiveReasons(isAdminOverride, nowMs);
        var affects = _hubState.Status is not null
            ? HubReducer.SortDegradedKinds(_hubState.Status.AffectsMe)
            : ImmutableArray<string>.Empty;

        if (reasons.IsEmpty)
        {
            return new HeaderIndicatorState
            {
                Visible = false,
                PrimaryKind = string.Empty,
                ExtraCount = 0,
                AffectsMe = affects,
            };
        }

        return new HeaderIndicatorState
        {
            Visible = true,
            PrimaryKind = reasons[0].Kind,
            ExtraCount = reasons.Length - 1,
            AffectsMe = affects,
        };
    }

    /// <summary>Remaining seconds until exclusive window start (upcoming) or end (active), corrected by server offset.</summary>
    public long? GetWindowCountdownSeconds(long? nowMs = null)
    {
        var win = _hubState.Status?.Window;
        if (win is null)
        {
            return null;
        }

        var now = nowMs ?? Clock.UtcNowMs();
        var target = win.Active ? win.NextEndAt : win.NextStartAt;
        if (!target.HasValue)
        {
            return null;
        }

        return Math.Max(0L, (target.Value - now) / 1000L);
    }

    /// <summary>
    /// Dev Plan §2.7: show window banner 30 minutes before start or during window,
    /// ONLY when <c>affects_me</c> contains <c>DEGRADED_KIND_WINDOW_ACTIVE</c>.
    /// </summary>
    public bool ShouldShowWindowBanner(long? nowMs = null)
    {
        var status = _hubState.Status;
        var win = status?.Window;
        if (status is null || win is null || !win.Enabled || !win.Effective)
        {
            return false;
        }

        var windowKind = ProtoEnumName.Get(DegradedKind.WindowActive);
        if (!status.AffectsMe.Contains(windowKind, StringComparer.Ordinal))
        {
            return false;
        }

        if (win.Active)
        {
            return true;
        }

        if (!win.NextStartAt.HasValue)
        {
            return false;
        }

        var remaining = win.NextStartAt.Value - (nowMs ?? Clock.UtcNowMs());
        return remaining >= 0 && remaining <= PreWindowBannerLeadMs;
    }

    /// <summary>
    /// Formats the dynamic exclusive window banner using <c>{start}</c>, <c>{end}</c>, <c>{countdown}</c>.
    /// Returns null when the banner should not be shown.
    /// </summary>
    public string? FormatWindowBanner(
        GuildLocale locale,
        bool clock24H = true,
        TimeZoneInfo? hubTimeZone = null,
        long? nowMs = null)
    {
        if (!ShouldShowWindowBanner(nowMs))
        {
            return null;
        }

        var win = _hubState.Status!.Window!;
        var start = ResolveWindowTime(win.Start, win.NextStartAt, locale, clock24H, hubTimeZone);
        var end = ResolveWindowTime(win.End, win.NextEndAt, locale, clock24H, hubTimeZone);
        var remSec = GetWindowCountdownSeconds(nowMs) ?? 60L;
        var countdown = L10n.FormatCountdown(remSec, locale);

        if (win.Active)
        {
            if (win.Manual && !string.IsNullOrEmpty(win.ManualBy) && win.ManualAt.HasValue)
            {
                var startedAt = GuildL10n.FormatClockTime(win.ManualAt.Value, locale, clock24H, hubTimeZone);
                return L10n.Format(locale, "window.banner.manual", ("name", win.ManualBy), ("time", startedAt), ("end", end));
            }

            return L10n.Format(locale, "window.banner.coding", ("end", end), ("countdown", countdown));
        }

        return L10n.Format(locale, "window.banner.before", ("start", start), ("countdown", countdown));
    }

    /// <summary>
    /// Formats the neutral hardware profile chip text (e.g. <c>"8 GB baseline"</c> / <c>"8 GB 基准"</c>,
    /// always paired with <see cref="StatusChipTone.Neutral"/>).
    /// </summary>
    public (string Label, string Tooltip, StatusChipTone Tone) GetProfileChipPresentation(GuildLocale locale)
    {
        var profile = _hubState.Status?.Profile;
        var label = L10n.FormatProfileChip(profile?.DisplayKey, profile?.Name, locale);
        var gb = profile is { MemoryBytes: > 0 }
            ? Math.Max(1, (int)Math.Round(profile.MemoryBytes / 1_073_741_824.0))
            : 8;
        var disk = !string.IsNullOrEmpty(profile?.DiskClass) ? profile.DiskClass : "small";
        var tooltip = L10n.Format(locale, "hub.profile.tooltip", ("name", label), ("gb", gb), ("disk", disk));
        return (label, tooltip, StatusChipTone.Neutral);
    }

    /// <summary>Builds the full localized header indicator &amp; flyout detail model.</summary>
    public HubStatusIndicatorModel BuildIndicatorModel(
        GuildLocale locale,
        bool? isAdminOverride = null,
        bool clock24H = true,
        TimeZoneInfo? hubTimeZone = null,
        long? nowMs = null)
    {
        var reasons = GetEffectiveReasons(isAdminOverride, nowMs);
        var indicator = GetEffectiveIndicator(isAdminOverride, nowMs);
        if (!indicator.Visible || reasons.IsEmpty)
        {
            return new HubStatusIndicatorModel(
                Visible: false,
                PrimaryKind: string.Empty,
                ChipText: string.Empty,
                ExtraBadgeText: null,
                AccessibilityLabel: string.Empty,
                Tone: StatusChipTone.Neutral,
                IconKey: "GhIconHubStatusPath",
                Reasons: Array.Empty<HubStatusReasonDetail>());
        }

        var details = reasons
            .Select(r => DescribeReason(r, locale, clock24H, hubTimeZone, nowMs))
            .ToArray();
        var chipText = FormatChipText(indicator.PrimaryKind, locale, clock24H, hubTimeZone);
        var extraBadge = indicator.ExtraCount > 0
            ? L10n.Format(locale, "hub.status.more", ("n", indicator.ExtraCount))
            : null;
        var a11y = L10n.Format(locale, "hub.status.a11y", ("chip", chipText));
        var (tone, icon) = AppearanceForKind(indicator.PrimaryKind);

        return new HubStatusIndicatorModel(
            Visible: true,
            PrimaryKind: indicator.PrimaryKind,
            ChipText: chipText,
            ExtraBadgeText: extraBadge,
            AccessibilityLabel: a11y,
            Tone: tone,
            IconKey: icon,
            Reasons: details);
    }

    private string FormatChipText(string primaryKind, GuildLocale locale, bool clock24H, TimeZoneInfo? tz)
    {
        if (primaryKind == ProtoEnumName.Get(DegradedKind.HubUnreachable))
            return L10n.Format(locale, "hub.status.unreachable.chip");
        if (primaryKind == ProtoEnumName.Get(DegradedKind.OnBattery))
            return L10n.Format(locale, "hub.status.battery.chip");
        if (primaryKind == ProtoEnumName.Get(DegradedKind.MemoryPressure))
            return L10n.Format(locale, "hub.status.memory.chip");
        if (primaryKind == ProtoEnumName.Get(DegradedKind.DiskLow))
            return L10n.Format(locale, "hub.status.disk.chip");
        if (primaryKind == ProtoEnumName.Get(DegradedKind.QueuePaused))
            return L10n.Format(locale, "hub.status.queuePaused.chip");
        if (primaryKind == ProtoEnumName.Get(DegradedKind.WindowActive))
        {
            var win = _hubState.Status?.Window;
            var end = ResolveWindowTime(win?.End, win?.NextEndAt, locale, clock24H, tz);
            return L10n.Format(locale, "hub.status.window.chip", ("end", end));
        }

        return primaryKind;
    }

    private HubStatusReasonDetail DescribeReason(
        DegradedReasonState reason,
        GuildLocale locale,
        bool clock24H,
        TimeZoneInfo? tz,
        long? nowMs)
    {
        var status = _hubState.Status;
        var (tone, icon) = AppearanceForKind(reason.Kind);

        if (reason.Kind == ProtoEnumName.Get(DegradedKind.HubUnreachable))
        {
            var duration = _connectionState.Status == StreamConnectionStatus.Reconnecting
                ? L10n.Format(locale, "hub.status.unreachable.duration", ("seconds", Math.Max(1, _connectionState.ReconnectAttempt * 2)))
                : L10n.Format(locale, "hub.status.unreachable");
            return new HubStatusReasonDetail(
                reason.Kind,
                L10n.Format(locale, "hub.status.unreachable.title"),
                L10n.Format(locale, "hub.status.unreachable.body"),
                duration,
                L10n.Format(locale, "hub.status.unreachable.action"),
                tone,
                icon);
        }

        if (reason.Kind == ProtoEnumName.Get(DegradedKind.OnBattery))
        {
            var mins = status?.Ups?.MinutesLeft ?? 0;
            var duration = mins > 0
                ? L10n.Format(locale, "hub.status.battery.duration", ("minutes", mins))
                : string.Empty;
            return new HubStatusReasonDetail(
                reason.Kind,
                L10n.Format(locale, "hub.status.battery.title"),
                L10n.Format(locale, "hub.status.battery.body"),
                duration,
                L10n.Format(locale, "hub.status.battery.action"),
                tone,
                icon);
        }

        if (reason.Kind == ProtoEnumName.Get(DegradedKind.MemoryPressure))
        {
            return new HubStatusReasonDetail(
                reason.Kind,
                L10n.Format(locale, "hub.status.memory.title"),
                L10n.Format(locale, "hub.status.memory.body"),
                L10n.Format(locale, "hub.status.memory.duration"),
                L10n.Format(locale, "hub.status.memory.action"),
                tone,
                icon);
        }

        if (reason.Kind == ProtoEnumName.Get(DegradedKind.DiskLow))
        {
            reason.Params.TryGetValue("next_cleanup_time", out var nextCleanup);
            var duration = !string.IsNullOrEmpty(nextCleanup)
                ? L10n.Format(locale, "hub.status.disk.duration", ("time", nextCleanup))
                : string.Empty;
            return new HubStatusReasonDetail(
                reason.Kind,
                L10n.Format(locale, "hub.status.disk.title"),
                L10n.Format(locale, "hub.status.disk.body"),
                duration,
                L10n.Format(locale, "hub.status.disk.action"),
                tone,
                icon);
        }

        if (reason.Kind == ProtoEnumName.Get(DegradedKind.QueuePaused))
        {
            var pausedBy = status?.Queue?.PausedBy;
            if (string.IsNullOrEmpty(pausedBy))
            {
                reason.Params.TryGetValue("name", out pausedBy);
            }

            var name = string.IsNullOrEmpty(pausedBy) ? L10n.Format(locale, "role.admin") : pausedBy;
            var time = status?.Queue?.PausedAt is long pausedAt
                ? GuildL10n.FormatClockTime(pausedAt, locale, clock24H, tz)
                : (reason.Params.TryGetValue("time", out var pTime) ? pTime : "—");
            return new HubStatusReasonDetail(
                reason.Kind,
                L10n.Format(locale, "hub.status.queuePaused.title", ("name", name), ("time", time)),
                L10n.Format(locale, "hub.status.queuePaused.body", ("name", name), ("time", time)),
                L10n.Format(locale, "hub.status.queuePaused.duration"),
                L10n.Format(locale, "hub.status.queuePaused.action", ("name", name)),
                tone,
                icon);
        }

        if (reason.Kind == ProtoEnumName.Get(DegradedKind.WindowActive))
        {
            var win = status?.Window;
            var end = ResolveWindowTime(win?.End, win?.NextEndAt, locale, clock24H, tz);
            var countdownSec = GetWindowCountdownSeconds(nowMs);
            var countdown = countdownSec.HasValue ? L10n.FormatCountdown(countdownSec.Value, locale) : string.Empty;

            string duration;
            if (win is { Manual: true } && !string.IsNullOrEmpty(win.ManualBy) && win.ManualAt.HasValue)
            {
                var started = GuildL10n.FormatClockTime(win.ManualAt.Value, locale, clock24H, tz);
                duration = L10n.Format(locale, "hub.status.window.manual", ("name", win.ManualBy), ("time", started), ("end", end));
            }
            else if (!string.IsNullOrEmpty(countdown))
            {
                duration = L10n.Format(locale, "hub.status.window.duration", ("end", end), ("countdown", countdown));
            }
            else
            {
                duration = string.Empty;
            }

            return new HubStatusReasonDetail(
                reason.Kind,
                L10n.Format(locale, "hub.status.window.title"),
                L10n.Format(locale, "hub.status.window.body", ("end", end)),
                duration,
                L10n.Format(locale, "hub.status.window.action", ("end", end)),
                tone,
                icon);
        }

        return new HubStatusReasonDetail(reason.Kind, reason.Kind, string.Empty, string.Empty, string.Empty, tone, icon);
    }

    private static string ResolveWindowTime(string? configured, long? unixMs, GuildLocale locale, bool clock24H, TimeZoneInfo? tz)
    {
        if (!string.IsNullOrEmpty(configured))
        {
            return configured;
        }

        if (unixMs.HasValue)
        {
            return GuildL10n.FormatClockTime(unixMs.Value, locale, clock24H, tz);
        }

        return "—";
    }

    private static (StatusChipTone Tone, string IconKey) AppearanceForKind(string kind)
    {
        if (kind == ProtoEnumName.Get(DegradedKind.HubUnreachable)) return (StatusChipTone.Critical, "GhIconAlertCriticalPath");
        if (kind == ProtoEnumName.Get(DegradedKind.OnBattery)) return (StatusChipTone.Critical, "GhIconUpsBatteryPath");
        if (kind == ProtoEnumName.Get(DegradedKind.MemoryPressure)) return (StatusChipTone.Warning, "GhIconAlertWarningPath");
        if (kind == ProtoEnumName.Get(DegradedKind.DiskLow)) return (StatusChipTone.Critical, "GhIconAlertCriticalPath");
        if (kind == ProtoEnumName.Get(DegradedKind.QueuePaused)) return (StatusChipTone.Warning, "GhIconBuildQueuePath");
        if (kind == ProtoEnumName.Get(DegradedKind.WindowActive)) return (StatusChipTone.Warning, "GhIconExclusiveWindowPath");
        return (StatusChipTone.Info, "GhIconHubStatusPath");
    }
}
