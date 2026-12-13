// Pure net8.0 ViewModel, RPC adapter, and stateful fake for P17 Settings
// (WP-156 + WP-185 + WP-186):
// - Appearance & Language preferences (en / zh-Hans)
// - Signed-in devices & session revoke
// - Role-gated V6 "Signing" link card (ONLY release_manager / admin / super_admin / owner -> P19 › Developer info)
// - "Privacy and diagnostics" section: live WhatIsRecordedSnapshot/Model, crash reports toggle
//   (default on; disabled when admin master switch is off), and "My diagnostics" list with
//   detail inspect, per-row Delete, and confirmed Delete all.

using System.Collections.ObjectModel;
using CommunityToolkit.Mvvm.ComponentModel;
using GuildHall.Core.Core;
using GuildHall.Core.Diagnostics;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.L10n;
using GuildHall.Core.Net;
using GuildHall.Core.Stores;

namespace GuildHall.Core.ViewModels.Admin;

/// <summary>Theme preference for Windows desktop Settings (P17).</summary>
public enum AppAppearancePreference
{
    System,
    Light,
    Dark,
}

/// <summary>Signed-in device row shown in P17 › Devices.</summary>
public sealed record SignedInDeviceItem(
    string Id,
    string DeviceName,
    string ClientKind,
    string AppVersion,
    long? LastSeenMs,
    long? RevokedAtMs,
    bool IsCurrent)
{
    public bool IsActive => RevokedAtMs is null;

    public static SignedInDeviceItem FromProto(Device d) => new(
        d.Id,
        string.IsNullOrWhiteSpace(d.DeviceName) ? d.Id : d.DeviceName,
        ProtoEnumName.Get(d.ClientKind),
        d.AppVersion,
        d.HasLastSeen ? d.LastSeen : null,
        d.HasRevokedAt ? d.RevokedAt : null,
        d.IsCurrent);
}

/// <summary>Single crash report belonging to the signed-in member (P17 › My diagnostics).</summary>
public sealed record MyDiagnosticReportItem(
    string Id,
    string Platform,
    string AppVersion,
    string BuildNumber,
    string OsVersion,
    string Kind,
    string ErrorCode,
    string StackHash,
    string Stack,
    bool Symbolicated,
    long CreatedAtMs)
{
    public string FirstStackLine
    {
        get
        {
            if (string.IsNullOrWhiteSpace(Stack))
            {
                return ErrorCode;
            }

            foreach (var rawLine in Stack.Split('\n'))
            {
                var line = rawLine.Trim();
                if (!string.IsNullOrEmpty(line))
                {
                    return line;
                }
            }

            return ErrorCode;
        }
    }

    public static MyDiagnosticReportItem FromProto(ClientError e) => new(
        e.Id,
        ProtoEnumName.Get(e.Platform),
        e.AppVersion,
        e.Build,
        e.OsVersion,
        ProtoEnumName.Get(e.Kind),
        e.ErrorCode,
        e.StackHash,
        e.Stack,
        e.Symbolicated,
        e.CreatedAt);
}

/// <summary>Read-only Signing summary displayed on the P17 Signing link card for release managers & admins.</summary>
public sealed record SigningCardSummary(
    string DevinfoPinCommit,
    bool VerifyPassed,
    int ExpiringSoonCount,
    WindowsSigningProviderKind WindowsProvider,
    string WindowsProviderLabelKey,
    bool ShowSmartScreenNote);

/// <summary>Live privacy & diagnostics state hydrated for P17.</summary>
public sealed record SettingsPrivacyPayload(
    int NoticeVersion,
    int AckedVersion,
    long? AckedAtMs,
    string NoticeTextEn,
    string NoticeTextZh,
    int PromptRetentionDays,
    bool ActiveTimeEnabled,
    bool MemberCrashReportsEnabled,
    bool AdminCrashReportsEnabled,
    int DiagnosticsRetentionDays);

/// <summary>Service boundary for P17 Settings.</summary>
public interface ISettingsServiceClient
{
    Task<IReadOnlyList<SignedInDeviceItem>> ListDevicesAsync(CancellationToken ct = default);
    Task<SignedInDeviceItem> RevokeDeviceAsync(string deviceId, CancellationToken ct = default);
    Task UpdateLanguageAsync(string languageTag, CancellationToken ct = default);
    Task<SettingsPrivacyPayload> LoadPrivacySnapshotAsync(CancellationToken ct = default);
    Task<(bool MemberEnabled, bool AdminEnabled)> SetMyCrashReportingAsync(bool enabled, CancellationToken ct = default);
    Task<(IReadOnlyList<MyDiagnosticReportItem> Reports, int RetentionDays)> ListMyDiagnosticsAsync(CancellationToken ct = default);
    Task DeleteMyDiagnosticAsync(string id, CancellationToken ct = default);
    Task<int> DeleteAllMyDiagnosticsAsync(CancellationToken ct = default);
    Task<SigningCardSummary> LoadSigningCardSummaryAsync(CancellationToken ct = default);
}

/// <summary>Live Connect RPC adapter for P17 Settings.</summary>
public sealed class RpcSettingsServiceClient : ISettingsServiceClient
{
    private readonly GuildRpcClient _rpc;

    public RpcSettingsServiceClient(GuildRpcClient rpc)
    {
        _rpc = rpc ?? throw new ArgumentNullException(nameof(rpc));
    }

    public async Task<IReadOnlyList<SignedInDeviceItem>> ListDevicesAsync(CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "AuthService",
            "ListDevices",
            new ListDevicesRequest(),
            ListDevicesResponse.Parser,
            ct).ConfigureAwait(false);
        return resp.Devices.Select(SignedInDeviceItem.FromProto).ToArray();
    }

    public async Task<SignedInDeviceItem> RevokeDeviceAsync(string deviceId, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "AuthService",
            "RevokeDevice",
            new RevokeDeviceRequest
            {
                IdempotencyKey = GuildUuidV7.Generate(),
                DeviceId = deviceId,
            },
            RevokeDeviceResponse.Parser,
            ct).ConfigureAwait(false);
        return SignedInDeviceItem.FromProto(resp.Device);
    }

    public async Task UpdateLanguageAsync(string languageTag, CancellationToken ct = default)
    {
        var normalized = GuildL10n.LocaleTag(GuildL10n.NormalizeLocale(languageTag));
        _ = await _rpc.CallAsync(
            "MeService",
            "UpdateProfile",
            new UpdateProfileRequest
            {
                IdempotencyKey = GuildUuidV7.Generate(),
                Language = normalized,
            },
            UpdateProfileResponse.Parser,
            ct).ConfigureAwait(false);
    }

    public async Task<SettingsPrivacyPayload> LoadPrivacySnapshotAsync(CancellationToken ct = default)
    {
        var me = await _rpc.GetMeAsync(ct).ConfigureAwait(false);
        var noticeResp = await _rpc.GetPrivacyNoticeAsync(null, ct).ConfigureAwait(false);
        var diagPolicy = await TryGetDiagnosticsRetentionAsync(ct).ConfigureAwait(false);
        var promptDays = 180;
        var activeTime = true;

        try
        {
            var settingsResp = await _rpc.CallAsync(
                "SettingsService",
                "GetSettings",
                new GetSettingsRequest(),
                GetSettingsResponse.Parser,
                ct).ConfigureAwait(false);
            foreach (var s in settingsResp.Settings)
            {
                if (s.Key == "privacy.prompt_retention_days" && int.TryParse(s.ValueJson.Trim('"'), out var parsedDays))
                {
                    promptDays = parsedDays;
                }
                else if (s.Key == "privacy.active_time.enabled" && bool.TryParse(s.ValueJson.Trim('"'), out var parsedActive))
                {
                    activeTime = parsedActive;
                }
            }
        }
        catch (GuildRpcException)
        {
            // Non-admin callers fall back to default retention & active-time settings.
        }

        return new SettingsPrivacyPayload(
            NoticeVersion: me.Privacy?.CurrentVersion ?? noticeResp.Notice?.Version ?? 1,
            AckedVersion: me.Privacy?.AckedVersion ?? 0,
            AckedAtMs: noticeResp.HasAckedAt ? noticeResp.AckedAt : null,
            NoticeTextEn: noticeResp.Notice?.TextEn ?? string.Empty,
            NoticeTextZh: noticeResp.Notice?.TextZh ?? string.Empty,
            PromptRetentionDays: promptDays,
            ActiveTimeEnabled: activeTime,
            MemberCrashReportsEnabled: me.CrashReports,
            AdminCrashReportsEnabled: me.CrashReportsAdminEnabled,
            DiagnosticsRetentionDays: diagPolicy);
    }

    private async Task<int> TryGetDiagnosticsRetentionAsync(CancellationToken ct)
    {
        try
        {
            var list = await _rpc.CallAsync(
                "MeService",
                "ListMyDiagnostics",
                new ListMyDiagnosticsRequest(),
                ListMyDiagnosticsResponse.Parser,
                ct).ConfigureAwait(false);
            return list.RetentionDays > 0 ? list.RetentionDays : 90;
        }
        catch (GuildRpcException)
        {
            return 90;
        }
    }

    public async Task<(bool MemberEnabled, bool AdminEnabled)> SetMyCrashReportingAsync(bool enabled, CancellationToken ct = default)
    {
        var resp = await _rpc.SetMyCrashReportingAsync(enabled, ct).ConfigureAwait(false);
        return (resp.Enabled, resp.AdminEnabled);
    }

    public async Task<(IReadOnlyList<MyDiagnosticReportItem> Reports, int RetentionDays)> ListMyDiagnosticsAsync(CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "MeService",
            "ListMyDiagnostics",
            new ListMyDiagnosticsRequest(),
            ListMyDiagnosticsResponse.Parser,
            ct).ConfigureAwait(false);
        var items = resp.Reports.Select(MyDiagnosticReportItem.FromProto).ToArray();
        return (items, resp.RetentionDays > 0 ? resp.RetentionDays : 90);
    }

    public async Task DeleteMyDiagnosticAsync(string id, CancellationToken ct = default)
    {
        _ = await _rpc.CallAsync(
            "MeService",
            "DeleteMyDiagnostic",
            new DeleteMyDiagnosticRequest
            {
                IdempotencyKey = GuildUuidV7.Generate(),
                Id = id,
            },
            DeleteMyDiagnosticResponse.Parser,
            ct).ConfigureAwait(false);
    }

    public async Task<int> DeleteAllMyDiagnosticsAsync(CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "MeService",
            "DeleteAllMyDiagnostics",
            new DeleteAllMyDiagnosticsRequest
            {
                IdempotencyKey = GuildUuidV7.Generate(),
                Confirm = true,
            },
            DeleteAllMyDiagnosticsResponse.Parser,
            ct).ConfigureAwait(false);
        return resp.Deleted;
    }

    public async Task<SigningCardSummary> LoadSigningCardSummaryAsync(CancellationToken ct = default)
    {
        var overview = await _rpc.CallAsync(
            "SigningService",
            "GetSigningOverview",
            new GetSigningOverviewRequest(),
            GetSigningOverviewResponse.Parser,
            ct).ConfigureAwait(false);
        var win = await _rpc.CallAsync(
            "SigningService",
            "GetWindowsSigningProvider",
            new GetWindowsSigningProviderRequest(),
            GetWindowsSigningProviderResponse.Parser,
            ct).ConfigureAwait(false);

        var kind = win.Provider?.Provider ?? WindowsSigningProviderKind.None;
        return new SigningCardSummary(
            DevinfoPinCommit: overview.Pin?.CommitSha ?? string.Empty,
            VerifyPassed: overview.Verify?.State == TestState.Passed,
            ExpiringSoonCount: overview.Counts?.ExpiringSoon ?? 0,
            WindowsProvider: kind,
            WindowsProviderLabelKey: WindowsProviderLabelKey(kind),
            ShowSmartScreenNote: kind is WindowsSigningProviderKind.None or WindowsSigningProviderKind.SelfSignedTest);
    }

    public static string WindowsProviderLabelKey(WindowsSigningProviderKind kind) => kind switch
    {
        WindowsSigningProviderKind.SelfSignedTest => "win.p19.signing.win.selfSigned",
        WindowsSigningProviderKind.LocalPfx => "win.p19.signing.win.localPfx",
        WindowsSigningProviderKind.External => "win.p19.signing.win.external",
        _ => "win.p19.signing.win.none",
    };
}

/// <summary>In-memory stateful fake for P17 unit tests and offline previews.</summary>
public sealed class FakeSettingsServiceClient : ISettingsServiceClient
{
    public List<SignedInDeviceItem> Devices { get; } = new()
    {
        new("dev_win_main", "Workstation-Win11", "CLIENT_KIND_WINDOWS", "0.1.0", 1_797_120_000_000, null, true),
        new("dev_ios_phone", "iPhone 16 Pro", "CLIENT_KIND_IOS", "0.1.0", 1_797_115_000_000, null, false),
    };

    public List<MyDiagnosticReportItem> MyDiagnostics { get; } = new()
    {
        new(
            "err_diag_1",
            "CLIENT_KIND_WINDOWS",
            "0.1.0",
            "42",
            "Windows 11 23H2",
            "CLIENT_ERROR_KIND_CRASH",
            "NullReferenceException",
            "sha256_stack_001",
            "at GuildHall.App.Pages.Admin.AdminHubPage.Refresh()\nat Microsoft.UI.Xaml.DispatcherQueue",
            true,
            1_797_110_000_000),
        new(
            "err_diag_2",
            "CLIENT_KIND_WINDOWS",
            "0.1.0",
            "42",
            "Windows 11 23H2",
            "CLIENT_ERROR_KIND_UNHANDLED_EXCEPTION",
            "TimeoutException",
            "sha256_stack_002",
            "at GuildHall.Core.Net.StreamClient.ReconnectAsync()",
            true,
            1_797_118_000_000),
    };

    public SettingsPrivacyPayload PrivacyPayload { get; set; } = new(
        NoticeVersion: 1,
        AckedVersion: 1,
        AckedAtMs: 1_797_000_000_000,
        NoticeTextEn: "Guild Hall records active time, prompts for {days} days, and opt-out crash reports.",
        NoticeTextZh: "Guild Hall 会记录活跃时间、保留 {days} 天的提示词以及可关闭的崩溃报告。",
        PromptRetentionDays: 180,
        ActiveTimeEnabled: true,
        MemberCrashReportsEnabled: true,
        AdminCrashReportsEnabled: true,
        DiagnosticsRetentionDays: 90);

    public SigningCardSummary SigningSummary { get; set; } = new(
        DevinfoPinCommit: "a1b2c3d4",
        VerifyPassed: true,
        ExpiringSoonCount: 0,
        WindowsProvider: WindowsSigningProviderKind.None,
        WindowsProviderLabelKey: "win.p19.signing.win.none",
        ShowSmartScreenNote: true);

    public string? LastSavedLanguage { get; private set; }
    public bool ShouldFail { get; set; }

    public Task<IReadOnlyList<SignedInDeviceItem>> ListDevicesAsync(CancellationToken ct = default)
    {
        if (ShouldFail) throw new InvalidOperationException("Settings service unavailable");
        return Task.FromResult<IReadOnlyList<SignedInDeviceItem>>(Devices.ToArray());
    }

    public Task<SignedInDeviceItem> RevokeDeviceAsync(string deviceId, CancellationToken ct = default)
    {
        if (ShouldFail) throw new InvalidOperationException("Revoke failed");
        var idx = Devices.FindIndex(d => d.Id == deviceId);
        if (idx < 0) throw new KeyNotFoundException($"Device not found: {deviceId}");
        var updated = Devices[idx] with { RevokedAtMs = DateTimeOffset.UtcNow.ToUnixTimeMilliseconds() };
        Devices[idx] = updated;
        return Task.FromResult(updated);
    }

    public Task UpdateLanguageAsync(string languageTag, CancellationToken ct = default)
    {
        LastSavedLanguage = GuildL10n.LocaleTag(GuildL10n.NormalizeLocale(languageTag));
        return Task.CompletedTask;
    }

    public Task<SettingsPrivacyPayload> LoadPrivacySnapshotAsync(CancellationToken ct = default)
    {
        if (ShouldFail) throw new InvalidOperationException("Privacy snapshot unavailable");
        return Task.FromResult(PrivacyPayload);
    }

    public Task<(bool MemberEnabled, bool AdminEnabled)> SetMyCrashReportingAsync(bool enabled, CancellationToken ct = default)
    {
        PrivacyPayload = PrivacyPayload with { MemberCrashReportsEnabled = enabled };
        return Task.FromResult((PrivacyPayload.MemberCrashReportsEnabled, PrivacyPayload.AdminCrashReportsEnabled));
    }

    public Task<(IReadOnlyList<MyDiagnosticReportItem> Reports, int RetentionDays)> ListMyDiagnosticsAsync(CancellationToken ct = default)
    {
        if (ShouldFail) throw new InvalidOperationException("Diagnostics unavailable");
        return Task.FromResult<(IReadOnlyList<MyDiagnosticReportItem>, int)>((MyDiagnostics.ToArray(), PrivacyPayload.DiagnosticsRetentionDays));
    }

    public Task DeleteMyDiagnosticAsync(string id, CancellationToken ct = default)
    {
        MyDiagnostics.RemoveAll(d => d.Id == id);
        return Task.CompletedTask;
    }

    public Task<int> DeleteAllMyDiagnosticsAsync(CancellationToken ct = default)
    {
        var count = MyDiagnostics.Count;
        MyDiagnostics.Clear();
        return Task.FromResult(count);
    }

    public Task<SigningCardSummary> LoadSigningCardSummaryAsync(CancellationToken ct = default)
        => Task.FromResult(SigningSummary);
}

/// <summary>Observable ViewModel for P17 Settings (WP-156 + WP-185 + WP-186).</summary>
public sealed class SettingsViewModel : ObservableObject
{
    private readonly ISettingsServiceClient _service;
    private readonly CrashReporter? _crashReporter;

    private MemberRoleSet _roles;
    private AppAppearancePreference _appearance = AppAppearancePreference.System;
    private GuildLocale _locale = GuildLocale.En;
    private SettingsPrivacyPayload _privacy = new(1, 1, null, string.Empty, string.Empty, 180, true, true, true, 90);
    private SigningCardSummary? _signingSummary;
    private MyDiagnosticReportItem? _selectedDiagnostic;
    private bool _isLoading;
    private bool _isMutating;
    private bool _isDeleteAllConfirmOpen;
    private string? _errorMessage;

    public SettingsViewModel(
        ISettingsServiceClient service,
        MemberRoleSet roles,
        CrashReporter? crashReporter = null)
    {
        _service = service ?? throw new ArgumentNullException(nameof(service));
        _roles = roles ?? throw new ArgumentNullException(nameof(roles));
        _crashReporter = crashReporter;
    }

    public ObservableCollection<SignedInDeviceItem> Devices { get; } = new();
    public ObservableCollection<MyDiagnosticReportItem> Diagnostics { get; } = new();

    public MemberRoleSet Roles
    {
        get => _roles;
        set
        {
            if (SetProperty(ref _roles, value))
            {
                OnPropertyChanged(nameof(ShouldShowSigningCard));
            }
        }
    }

    /// <summary>Strict V6 role gate (WP-156, R34): ONLY release_manager / admin / super_admin / owner see Signing link card.</summary>
    public bool ShouldShowSigningCard => _roles.CanViewSigningTab;

    public AppAppearancePreference Appearance
    {
        get => _appearance;
        set => SetProperty(ref _appearance, value);
    }

    public GuildLocale Locale
    {
        get => _locale;
        set => SetProperty(ref _locale, value);
    }

    public bool MemberCrashReportsEnabled => _privacy.MemberCrashReportsEnabled;
    public bool AdminCrashReportsEnabled => _privacy.AdminCrashReportsEnabled;
    public bool EffectiveCrashReportsEnabled => _privacy.MemberCrashReportsEnabled && _privacy.AdminCrashReportsEnabled;
    public int PromptRetentionDays => _privacy.PromptRetentionDays;
    public int DiagnosticsRetentionDays => _privacy.DiagnosticsRetentionDays;
    public bool ActiveTimeEnabled => _privacy.ActiveTimeEnabled;

    public WhatIsRecordedSnapshot WhatIsRecordedSnapshot => new(
        NoticeVersion: _privacy.NoticeVersion,
        AckedVersion: _privacy.AckedVersion,
        AckedAtMs: _privacy.AckedAtMs,
        NoticeTextEn: _privacy.NoticeTextEn,
        NoticeTextZh: _privacy.NoticeTextZh,
        PromptRetentionDays: _privacy.PromptRetentionDays,
        ActiveTimeEnabled: _privacy.ActiveTimeEnabled,
        MemberCrashReportsEnabled: _privacy.MemberCrashReportsEnabled,
        AdminCrashReportsEnabled: _privacy.AdminCrashReportsEnabled,
        DiagnosticsRetentionDays: _privacy.DiagnosticsRetentionDays);

    public SigningCardSummary? SigningSummary
    {
        get => _signingSummary;
        private set => SetProperty(ref _signingSummary, value);
    }

    public MyDiagnosticReportItem? SelectedDiagnostic
    {
        get => _selectedDiagnostic;
        set => SetProperty(ref _selectedDiagnostic, value);
    }

    public bool IsLoading
    {
        get => _isLoading;
        private set => SetProperty(ref _isLoading, value);
    }

    public bool IsMutating
    {
        get => _isMutating;
        private set => SetProperty(ref _isMutating, value);
    }

    public bool IsDeleteAllConfirmOpen
    {
        get => _isDeleteAllConfirmOpen;
        set => SetProperty(ref _isDeleteAllConfirmOpen, value);
    }

    public string? ErrorMessage
    {
        get => _errorMessage;
        private set => SetProperty(ref _errorMessage, value);
    }

    /// <summary>Exact WP-186 Delete all confirmation string in en or zh-Hans.</summary>
    public string DeleteAllConfirmationText(GuildLocale locale)
        => AdminL10n.Get(locale, "win.settings.diag.deleteAllConfirm", ("n", Diagnostics.Count));

    public string WindowsSigningLabel(GuildLocale locale)
        => AdminL10n.Get(locale, SigningSummary?.WindowsProviderLabelKey ?? "win.p19.signing.win.none");

    public async Task LoadAsync(CancellationToken ct = default)
    {
        IsLoading = true;
        ErrorMessage = null;
        try
        {
            var devices = await _service.ListDevicesAsync(ct).ConfigureAwait(false);
            Devices.Clear();
            foreach (var d in devices)
            {
                Devices.Add(d);
            }

            _privacy = await _service.LoadPrivacySnapshotAsync(ct).ConfigureAwait(false);
            _crashReporter?.UpdateSwitches(_privacy.MemberCrashReportsEnabled, _privacy.AdminCrashReportsEnabled);
            NotifyPrivacyProperties();

            var (reports, retentionDays) = await _service.ListMyDiagnosticsAsync(ct).ConfigureAwait(false);
            Diagnostics.Clear();
            foreach (var r in reports)
            {
                Diagnostics.Add(r);
            }

            if (retentionDays != _privacy.DiagnosticsRetentionDays)
            {
                _privacy = _privacy with { DiagnosticsRetentionDays = retentionDays };
                NotifyPrivacyProperties();
            }

            if (ShouldShowSigningCard)
            {
                SigningSummary = await _service.LoadSigningCardSummaryAsync(ct).ConfigureAwait(false);
            }
            else
            {
                SigningSummary = null;
            }
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
        }
        finally
        {
            IsLoading = false;
        }
    }

    public async Task SaveLanguageAsync(GuildLocale nextLocale, CancellationToken ct = default)
    {
        Locale = nextLocale;
        try
        {
            await _service.UpdateLanguageAsync(GuildL10n.LocaleTag(nextLocale), ct).ConfigureAwait(false);
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
        }
    }

    public async Task RevokeDeviceAsync(string deviceId, CancellationToken ct = default)
    {
        IsMutating = true;
        ErrorMessage = null;
        try
        {
            var updated = await _service.RevokeDeviceAsync(deviceId, ct).ConfigureAwait(false);
            for (var i = 0; i < Devices.Count; i++)
            {
                if (Devices[i].Id == updated.Id)
                {
                    Devices[i] = updated;
                    break;
                }
            }
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
        }
        finally
        {
            IsMutating = false;
        }
    }

    /// <summary>Toggles member crash reporting (no-op if admin master switch is off).</summary>
    public async Task SetMyCrashReportingAsync(bool enabled, CancellationToken ct = default)
    {
        if (!AdminCrashReportsEnabled)
        {
            return;
        }

        IsMutating = true;
        ErrorMessage = null;
        try
        {
            var (memberOn, adminOn) = await _service.SetMyCrashReportingAsync(enabled, ct).ConfigureAwait(false);
            _privacy = _privacy with
            {
                MemberCrashReportsEnabled = memberOn,
                AdminCrashReportsEnabled = adminOn,
            };
            _crashReporter?.UpdateSwitches(memberOn, adminOn);
            NotifyPrivacyProperties();
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
        }
        finally
        {
            IsMutating = false;
        }
    }

    public async Task DeleteDiagnosticAsync(string id, CancellationToken ct = default)
    {
        IsMutating = true;
        ErrorMessage = null;
        try
        {
            await _service.DeleteMyDiagnosticAsync(id, ct).ConfigureAwait(false);
            for (var i = Diagnostics.Count - 1; i >= 0; i--)
            {
                if (Diagnostics[i].Id == id)
                {
                    Diagnostics.RemoveAt(i);
                }
            }

            if (SelectedDiagnostic?.Id == id)
            {
                SelectedDiagnostic = null;
            }
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
        }
        finally
        {
            IsMutating = false;
        }
    }

    public async Task<int> ConfirmDeleteAllDiagnosticsAsync(CancellationToken ct = default)
    {
        IsMutating = true;
        ErrorMessage = null;
        try
        {
            var deleted = await _service.DeleteAllMyDiagnosticsAsync(ct).ConfigureAwait(false);
            Diagnostics.Clear();
            SelectedDiagnostic = null;
            IsDeleteAllConfirmOpen = false;
            return deleted;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return 0;
        }
        finally
        {
            IsMutating = false;
        }
    }

    /// <summary>Updates live privacy settings on stream <c>setting.changed</c> so WhatIsRecordedCard updates in &lt;2 s.</summary>
    public void ApplyLivePrivacyUpdate(int? promptRetentionDays = null, bool? activeTimeEnabled = null, bool? adminCrashEnabled = null, int? diagnosticsRetentionDays = null)
    {
        _privacy = _privacy with
        {
            PromptRetentionDays = promptRetentionDays ?? _privacy.PromptRetentionDays,
            ActiveTimeEnabled = activeTimeEnabled ?? _privacy.ActiveTimeEnabled,
            AdminCrashReportsEnabled = adminCrashEnabled ?? _privacy.AdminCrashReportsEnabled,
            DiagnosticsRetentionDays = diagnosticsRetentionDays ?? _privacy.DiagnosticsRetentionDays,
        };
        _crashReporter?.UpdateSwitches(_privacy.MemberCrashReportsEnabled, _privacy.AdminCrashReportsEnabled);
        NotifyPrivacyProperties();
    }

    public IReadOnlyList<string> RenderedAuditStrings(GuildLocale locale)
    {
        var lines = new List<string>
        {
            GuildL10n.Shared.Format(locale, "page.p17.title"),
            AdminL10n.Get(locale, "win.settings.appearance"),
            AdminL10n.Get(locale, "win.settings.devices"),
            AdminL10n.Get(locale, "win.settings.privacy.section"),
            WhatIsRecordedModel.Create(WhatIsRecordedSnapshot, locale).AllRenderedText,
            AdminL10n.Get(locale, "win.settings.diag.switch"),
            AdminL10n.Get(locale, "win.settings.diag.helpLine"),
            AdminL10n.Get(locale, "win.settings.diag.mineTitle"),
            AdminL10n.Get(locale, "win.settings.diag.mineEmpty"),
        };

        if (!AdminCrashReportsEnabled)
        {
            lines.Add(AdminL10n.Get(locale, "win.settings.diag.adminOff"));
        }

        if (ShouldShowSigningCard)
        {
            lines.Add(AdminL10n.Get(locale, "win.settings.signing.cardTitle"));
            lines.Add(AdminL10n.Get(locale, "win.settings.signing.open"));
            lines.Add(WindowsSigningLabel(locale));
        }

        return lines;
    }

    private void NotifyPrivacyProperties()
    {
        OnPropertyChanged(nameof(MemberCrashReportsEnabled));
        OnPropertyChanged(nameof(AdminCrashReportsEnabled));
        OnPropertyChanged(nameof(EffectiveCrashReportsEnabled));
        OnPropertyChanged(nameof(PromptRetentionDays));
        OnPropertyChanged(nameof(DiagnosticsRetentionDays));
        OnPropertyChanged(nameof(ActiveTimeEnabled));
        OnPropertyChanged(nameof(WhatIsRecordedSnapshot));
    }
}
