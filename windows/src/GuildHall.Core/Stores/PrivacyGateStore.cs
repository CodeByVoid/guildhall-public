// V6 Privacy Notice Gate store (Dev Plan §2.7, §7.16, §8.1; Master Plan R38, Q17, Q37; WP-150/WP-151).
// Rules:
// - Covers the entire workspace before Home whenever CurrentVersion > 0 && AckedVersion < CurrentVersion.
// - Exactly ONE acknowledgement button ("I have read this" / "我已阅读") — no decline or close.
// - Unblocks ONLY after MeService.AckPrivacyNotice succeeds on the hub.
// - When a newer notice version is published while the user is actively typing, defers showing until
//   next app start or return to foreground (§7.16).
// - If CurrentVersion == 0 (no notice published yet before P28 step 12), there is no gate.

using CommunityToolkit.Mvvm.ComponentModel;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.L10n;
using GuildHall.Core.Net;
using GuildHall.Core.State.Reducers;

namespace GuildHall.Core.Stores;

/// <summary>Testable RPC boundary for <c>MeService.GetPrivacyNotice</c> and <c>AckPrivacyNotice</c>.</summary>
public interface IPrivacyServiceClient
{
    Task<GetPrivacyNoticeResponse> GetPrivacyNoticeAsync(int? version = null, CancellationToken cancellationToken = default);
    Task<AckPrivacyNoticeResponse> AckPrivacyNoticeAsync(int version, string client, string deviceId, CancellationToken cancellationToken = default);
}

/// <summary>Live Connect RPC implementation backed by <see cref="GuildRpcClient"/>.</summary>
public sealed class RpcPrivacyServiceClient : IPrivacyServiceClient
{
    private readonly GuildRpcClient _rpc;

    public RpcPrivacyServiceClient(GuildRpcClient rpc)
    {
        _rpc = rpc ?? throw new ArgumentNullException(nameof(rpc));
    }

    public Task<GetPrivacyNoticeResponse> GetPrivacyNoticeAsync(int? version = null, CancellationToken cancellationToken = default)
        => _rpc.GetPrivacyNoticeAsync(version, cancellationToken);

    public Task<AckPrivacyNoticeResponse> AckPrivacyNoticeAsync(int version, string client, string deviceId, CancellationToken cancellationToken = default)
        => _rpc.AckPrivacyNoticeAsync(version, client, deviceId, cancellationToken);
}

/// <summary>Observable state machine for the V6 full-screen Privacy Notice Gate.</summary>
public sealed class PrivacyGateStore : ObservableObject
{
    private readonly IPrivacyServiceClient _service;
    private readonly string _clientDescriptor;
    private readonly string _deviceId;

    private PrivacyRecord? _privacy;
    private PrivacyNotice? _notice;
    private string _contactAdminName = string.Empty;
    private long? _ackedAtMs;
    private int _promptRetentionDays = 180;
    private bool _showAlternateLanguage;
    private bool _isLoading;
    private bool _isSubmitting;
    private string? _loadError;
    private string? _ackError;
    private int? _deferredPublishedVersion;

    public PrivacyGateStore(
        IPrivacyServiceClient service,
        string clientDescriptor = "windows 0.1.0",
        string? deviceId = null)
    {
        _service = service ?? throw new ArgumentNullException(nameof(service));
        _clientDescriptor = clientDescriptor;
        _deviceId = string.IsNullOrWhiteSpace(deviceId) ? GuildUlid.Generate("dev_") : deviceId;
    }

    public PrivacyRecord? Privacy
    {
        get => _privacy;
        private set
        {
            if (SetProperty(ref _privacy, value))
            {
                OnPropertyChanged(nameof(IsBlockingWorkspace));
                OnPropertyChanged(nameof(CurrentVersion));
                OnPropertyChanged(nameof(AckedVersion));
            }
        }
    }

    public PrivacyNotice? Notice
    {
        get => _notice;
        private set
        {
            if (SetProperty(ref _notice, value))
            {
                OnPropertyChanged(nameof(CurrentVersion));
            }
        }
    }

    public string ContactAdminName
    {
        get => _contactAdminName;
        private set => SetProperty(ref _contactAdminName, value);
    }

    public long? AckedAtMs
    {
        get => _ackedAtMs;
        private set => SetProperty(ref _ackedAtMs, value);
    }

    public int PromptRetentionDays
    {
        get => _promptRetentionDays;
        set => SetProperty(ref _promptRetentionDays, value > 0 ? value : 180);
    }

    public bool ShowAlternateLanguage
    {
        get => _showAlternateLanguage;
        set => SetProperty(ref _showAlternateLanguage, value);
    }

    public bool IsLoading
    {
        get => _isLoading;
        private set => SetProperty(ref _isLoading, value);
    }

    public bool IsSubmitting
    {
        get => _isSubmitting;
        private set => SetProperty(ref _isSubmitting, value);
    }

    public string? LoadError
    {
        get => _loadError;
        private set => SetProperty(ref _loadError, value);
    }

    public string? AckError
    {
        get => _ackError;
        private set => SetProperty(ref _ackError, value);
    }

    public int CurrentVersion => _privacy?.CurrentVersion ?? _notice?.Version ?? 0;
    public int AckedVersion => _privacy?.AckedVersion ?? 0;
    public int? DeferredPublishedVersion => _deferredPublishedVersion;

    /// <summary>
    /// True whenever the member must acknowledge the published privacy notice before accessing Home.
    /// False if no notice has been published yet (<c>CurrentVersion == 0</c>) per §7.16.
    /// </summary>
    public bool IsBlockingWorkspace => _privacy is not null && _privacy.CurrentVersion > 0 && _privacy.NeedsAck;

    public void ToggleAlternateLanguage() => ShowAlternateLanguage = !ShowAlternateLanguage;

    /// <summary>Returns the effective locale currently displayed for the notice body.</summary>
    public GuildLocale EffectiveBodyLocale(GuildLocale appLocale)
        => ShowAlternateLanguage
            ? (appLocale == GuildLocale.En ? GuildLocale.ZhHans : GuildLocale.En)
            : appLocale;

    /// <summary>Returns the toggle button label (<c>"Show in English"</c> / <c>"显示中文"</c>).</summary>
    public string AlternateLanguageButtonLabel(GuildLocale appLocale, GuildL10n? l10n = null)
    {
        var engine = l10n ?? GuildL10n.Shared;
        var bodyLocale = EffectiveBodyLocale(appLocale);
        return bodyLocale == GuildLocale.En
            ? engine.Format(appLocale, "win.privacy.toggleToZh")
            : engine.Format(appLocale, "win.privacy.toggleToEn");
    }

    /// <summary>Returns the notice text rendered in the active or toggled alternate language.</summary>
    public string GetNoticeBody(GuildLocale appLocale)
    {
        if (_notice is null)
        {
            return string.Empty;
        }

        var bodyLocale = EffectiveBodyLocale(appLocale);
        var raw = bodyLocale == GuildLocale.ZhHans
            ? (string.IsNullOrEmpty(_notice.TextZh) ? _notice.TextEn : _notice.TextZh)
            : (string.IsNullOrEmpty(_notice.TextEn) ? _notice.TextZh : _notice.TextEn);
        return raw.Replace("{days}", PromptRetentionDays.ToString(System.Globalization.CultureInfo.InvariantCulture), StringComparison.Ordinal);
    }

    /// <summary>Returns <c>"Questions? Contact {admin}"</c> / <c>"有疑问？请联系 {admin}"</c>.</summary>
    public string FormatContactLine(GuildLocale appLocale, GuildL10n? l10n = null)
    {
        var engine = l10n ?? GuildL10n.Shared;
        var admin = string.IsNullOrWhiteSpace(ContactAdminName)
            ? engine.Format(appLocale, "role.owner")
            : ContactAdminName;
        return engine.Format(appLocale, "privacy.notice.contact", ("admin", admin));
    }

    /// <summary>Applies privacy state received from <c>CompleteLogin</c>, <c>GetMe</c>, or <c>Welcome</c>.</summary>
    public async Task SyncStateAsync(PrivacyRecord? state, CancellationToken cancellationToken = default)
    {
        Privacy = state;
        _deferredPublishedVersion = null;
        if (IsBlockingWorkspace)
        {
            await LoadCurrentNoticeAsync(cancellationToken).ConfigureAwait(false);
        }
    }

    /// <summary>
    /// Handles a <c>privacy.notice_published</c> version bump on topic <c>me</c> (R38, §7.16).
    /// When <paramref name="isUserActivelyTyping"/> is true, defers showing the blocking gate until
    /// <see cref="OnAppForegroundAsync"/> runs at the next foreground/start.
    /// </summary>
    public async Task HandlePublishedNoticeVersionAsync(
        int newVersion,
        bool isUserActivelyTyping = false,
        CancellationToken cancellationToken = default)
    {
        if (newVersion <= 0)
        {
            return;
        }

        if (isUserActivelyTyping && !IsBlockingWorkspace)
        {
            _deferredPublishedVersion = Math.Max(_deferredPublishedVersion ?? 0, newVersion);
            return;
        }

        var acked = _privacy?.AckedVersion ?? 0;
        var updated = new PrivacyRecord
        {
            CurrentVersion = newVersion,
            AckedVersion = acked,
            NeedsAck = acked < newVersion,
        };
        await SyncStateAsync(updated, cancellationToken).ConfigureAwait(false);
    }

    /// <summary>Called on app start or return to foreground (§7.16): promotes any deferred notice version.</summary>
    public async Task OnAppForegroundAsync(CancellationToken cancellationToken = default)
    {
        if (_deferredPublishedVersion is int pendingVersion && pendingVersion > AckedVersion)
        {
            _deferredPublishedVersion = null;
            await HandlePublishedNoticeVersionAsync(pendingVersion, isUserActivelyTyping: false, cancellationToken).ConfigureAwait(false);
            return;
        }

        if (IsBlockingWorkspace && _notice is null)
        {
            await LoadCurrentNoticeAsync(cancellationToken).ConfigureAwait(false);
        }
    }

    /// <summary>Loads the published notice from <c>MeService.GetPrivacyNotice</c>.</summary>
    public async Task<bool> LoadCurrentNoticeAsync(CancellationToken cancellationToken = default)
    {
        IsLoading = true;
        LoadError = null;
        try
        {
            var resp = await _service.GetPrivacyNoticeAsync(null, cancellationToken).ConfigureAwait(false);
            if (resp.Notice is not null)
            {
                Notice = resp.Notice;
            }

            if (resp.HasAckedAt)
            {
                AckedAtMs = resp.AckedAt;
            }

            ContactAdminName = resp.ContactAdminName;
            return true;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            LoadError = ex.Message;
            return false;
        }
        finally
        {
            IsLoading = false;
        }
    }

    /// <summary>
    /// Calls <c>MeService.AckPrivacyNotice</c> when the member clicks the single
    /// <c>"I have read this"</c> / <c>"我已阅读"</c> button. Unblocks Home ONLY on server confirmation.
    /// </summary>
    public async Task<bool> AcknowledgeAsync(CancellationToken cancellationToken = default)
    {
        var version = CurrentVersion;
        if (version <= 0)
        {
            return false;
        }

        IsSubmitting = true;
        AckError = null;
        try
        {
            var resp = await _service.AckPrivacyNoticeAsync(version, _clientDescriptor, _deviceId, cancellationToken).ConfigureAwait(false);
            AckedAtMs = resp.AckedAt > 0 ? resp.AckedAt : AckedAtMs;

            if (resp.Privacy is not null)
            {
                Privacy = PrivacyRecord.FromProto(resp.Privacy);
            }
            else
            {
                var latest = Math.Max(CurrentVersion, version);
                Privacy = new PrivacyRecord
                {
                    CurrentVersion = latest,
                    AckedVersion = version,
                    NeedsAck = version < latest,
                };
            }

            return !IsBlockingWorkspace;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            AckError = ex.Message;
            return false;
        }
        finally
        {
            IsSubmitting = false;
        }
    }
}
