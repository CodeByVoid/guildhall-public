// Process-wide desktop session sharing ONE StreamClient WebSocket, ONE GuildRpcClient,
// SQLite cache/outbox, CrashReporter, HubStatusStore, PrivacyGateStore, and SetupWizardStore
// across all open WinUI 3 windows (Dev Plan §2.7, §8.3, §8.7, WP-150/WP-151).

using System.Globalization;
using CommunityToolkit.Mvvm.ComponentModel;
using GuildHall.Core.Auth;
using GuildHall.Core.Core;
using GuildHall.Core.Data;
using GuildHall.Core.Diagnostics;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.L10n;
using GuildHall.Core.Net;
using GuildHall.Core.State.Reducers;
using GuildHall.Core.Stores;

namespace GuildHall.App.Services;

/// <summary>Shared application session coordinator for all desktop windows.</summary>
public sealed class AppSession : ObservableObject, IAsyncDisposable
{
    private readonly ITokenVault _tokenVault;
    private readonly GuildCacheStore _cacheStore;
    private readonly GuildOutboxStore _outboxStore;
    private readonly SetupResumeStore _setupResumeStore;
    private readonly HttpClient _crashHttpClient = new();
    private readonly ServerOffsetClock _clock = new();

    private GuildRpcClient? _rpcClient;
    private StreamClient? _streamClient;
    private StreamSubscriptionHandle? _meSubscription;
    private StreamSubscriptionHandle? _hubSubscription;
    private PrivacyGateStore? _privacyGate;
    private SetupWizardStore? _setupWizard;

    private GuildLocale _locale;
    private bool _isAuthenticated;
    private bool _isAdmin;
    private string _hubAddress = string.Empty;
    private string _deviceId = string.Empty;
    private MemberRecord? _currentMember;
    private MeState _meState = MeState.Initial();
    private DeepLinkRoute? _pendingDeepLink;
    private bool _memberCrashReportsEnabled = true;
    private bool _adminCrashReportsEnabled = true;
    private int _promptRetentionDays = 180;
    private int _diagnosticsRetentionDays = 90;

    public AppSession(ITokenVault? tokenVault = null, GuildCacheStore? cacheStore = null)
    {
        _tokenVault = tokenVault ?? new PasswordVaultTokenStore();
        _cacheStore = cacheStore ?? new GuildCacheStore();
        _outboxStore = new GuildOutboxStore(_cacheStore);
        _setupResumeStore = new SetupResumeStore(_cacheStore, _clock);
        HubStatus = new HubStatusStore(_clock, GuildL10n.Shared);
        CrashReporter = new CrashReporter(
            new HttpCrashUploadTransport(_crashHttpClient),
            new LocalCrashQueue(),
            _clock);

        _locale = GuildL10n.NormalizeLocale(CultureInfo.CurrentUICulture.Name);
        LoadPackagedReswCatalogs();
        CrashReporter.InstallProcessHooks();

        var existing = _tokenVault.Load();
        if (existing is not null)
        {
            _hubAddress = existing.HubUrl;
            _deviceId = string.IsNullOrEmpty(existing.DeviceId) ? GuildUlid.Generate("dev_") : existing.DeviceId;
        }
        else
        {
            _deviceId = GuildUlid.Generate("dev_");
        }
    }

    public HubStatusStore HubStatus { get; }
    public CrashReporter CrashReporter { get; }
    public GuildCacheStore CacheStore => _cacheStore;
    public GuildOutboxStore OutboxStore => _outboxStore;
    public ITokenVault TokenVault => _tokenVault;
    public GuildRpcClient? RpcClient => _rpcClient;
    public StreamClient? StreamClient => _streamClient;
    public PrivacyGateStore? PrivacyGate => _privacyGate;
    public SetupWizardStore? SetupWizard => _setupWizard;

    public GuildLocale Locale
    {
        get => _locale;
        set
        {
            if (SetProperty(ref _locale, value))
            {
                LocaleChanged?.Invoke(this, value);
            }
        }
    }

    public bool IsAuthenticated
    {
        get => _isAuthenticated;
        private set
        {
            if (SetProperty(ref _isAuthenticated, value))
            {
                AuthStateChanged?.Invoke(this, EventArgs.Empty);
            }
        }
    }

    public bool IsAdmin
    {
        get => _isAdmin;
        private set
        {
            if (SetProperty(ref _isAdmin, value))
            {
                HubStatus.IsAdmin = value;
            }
        }
    }

    public string HubAddress
    {
        get => _hubAddress;
        private set => SetProperty(ref _hubAddress, value);
    }

    public string DeviceId => _deviceId;

    public MemberRecord? CurrentMember
    {
        get => _currentMember;
        private set => SetProperty(ref _currentMember, value);
    }

    public MeState MeState
    {
        get => _meState;
        private set => SetProperty(ref _meState, value);
    }

    public bool IsPrivacyBlocked => _privacyGate?.IsBlockingWorkspace == true;

    public event EventHandler<GuildLocale>? LocaleChanged;
    public event EventHandler? AuthStateChanged;
    public event EventHandler? PrivacyStateChanged;
    public event EventHandler<DeepLinkRoute>? DeepLinkDispatched;

    public void ToggleLocale()
    {
        Locale = Locale == GuildLocale.En ? GuildLocale.ZhHans : GuildLocale.En;
    }

    /// <summary>Restores a previously signed-in session from <c>PasswordVault</c> on startup.</summary>
    public async Task<bool> TryRestoreSessionAsync(CancellationToken ct = default)
    {
        var tokens = _tokenVault.Load();
        if (tokens is null || !tokens.HasRefreshToken ||
            !HubHostValidator.TryValidateHubBaseUri(tokens.HubUrl, out var hubUri, out _) ||
            hubUri is null)
        {
            return false;
        }

        _deviceId = string.IsNullOrEmpty(tokens.DeviceId) ? _deviceId : tokens.DeviceId;
        await EstablishSessionAsync(hubUri, initialPrivacy: null, ct).ConfigureAwait(false);
        return IsAuthenticated;
    }

    /// <summary>
    /// Executes P01 Feishu PKCE loopback sign-in flow against <paramref name="rawHubAddress"/>.
    /// </summary>
    public async Task<(Uri AuthorizeUri, PkceChallenge Pkce, LoopbackOAuthListener Listener, Uri HubUri)> BeginFeishuLoopbackSignInAsync(
        string rawHubAddress,
        CancellationToken ct = default)
    {
        if (!HubHostValidator.TryValidateHubBaseUri(rawHubAddress, out var hubUri, out var err) || hubUri is null)
        {
            throw new ArgumentException(err ?? "Invalid hub address.", nameof(rawHubAddress));
        }

        var listener = LoopbackOAuthListener.Start();
        var pkce = PkceOAuthHelper.CreateChallenge();

        using var authRpc = new GuildRpcClient(new GuildRpcClientOptions
        {
            HubBaseUri = hubUri,
            TokenVault = _tokenVault,
            Language = GuildL10n.LocaleTag(Locale),
            Clock = _clock,
        });

        try
        {
            var start = await authRpc.StartFeishuLoginAsync(_deviceId, listener.Port, ct).ConfigureAwait(false);
            var serverPkce = pkce with { State = string.IsNullOrEmpty(start.State) ? pkce.State : start.State };
            var authorizeUri = PkceOAuthHelper.BuildAuthorizeUri(start.AuthorizeUrl, serverPkce);
            return (authorizeUri, serverPkce, listener, hubUri);
        }
        catch
        {
            listener.Dispose();
            throw;
        }
    }

    /// <summary>Completes Feishu sign-in with the loopback authorization code and enters the Privacy Notice Gate if needed.</summary>
    public async Task CompleteFeishuSignInAsync(
        Uri hubUri,
        string oneTimeCode,
        PkceChallenge pkce,
        int loopbackPort,
        CancellationToken ct = default)
    {
        var rpc = new GuildRpcClient(new GuildRpcClientOptions
        {
            HubBaseUri = hubUri,
            TokenVault = _tokenVault,
            Language = GuildL10n.LocaleTag(Locale),
            Clock = _clock,
        });

        CompleteLoginResponse loginResp;
        try
        {
            loginResp = await rpc.CompleteLoginAsync(oneTimeCode, pkce.CodeVerifier, _deviceId, loopbackPort, ct).ConfigureAwait(false);
        }
        catch
        {
            rpc.Dispose();
            throw;
        }

        if (!string.IsNullOrEmpty(loginResp.DeviceId))
        {
            _deviceId = loginResp.DeviceId;
        }

        rpc.Dispose();
        await EstablishSessionAsync(hubUri, PrivacyRecord.FromProto(loginResp.Privacy), ct).ConfigureAwait(false);
    }

    private async Task EstablishSessionAsync(Uri hubUri, PrivacyRecord? initialPrivacy, CancellationToken ct)
    {
        await TearDownConnectionAsync().ConfigureAwait(false);

        HubAddress = hubUri.ToString().TrimEnd('/');

        _rpcClient = new GuildRpcClient(new GuildRpcClientOptions
        {
            HubBaseUri = hubUri,
            TokenVault = _tokenVault,
            Language = GuildL10n.LocaleTag(Locale),
            Clock = _clock,
        });
        _rpcClient.DeviceRevoked += async (_, _) => await SignOutAsync().ConfigureAwait(false);

        _privacyGate = new PrivacyGateStore(new RpcPrivacyServiceClient(_rpcClient), "windows 0.1.0", _deviceId);
        _privacyGate.PropertyChanged += (_, e) =>
        {
            if (e.PropertyName == nameof(PrivacyGateStore.IsBlockingWorkspace))
            {
                PrivacyStateChanged?.Invoke(this, EventArgs.Empty);
                _ = OnPrivacyGateChangedAsync();
            }
        };

        _setupWizard = new SetupWizardStore(
            HubAddress,
            new RpcSetupWizardService(_rpcClient),
            _setupResumeStore,
            new SetupStepRegistry(enableWp197Slots: false),
            _clock);

        if (initialPrivacy is not null)
        {
            await _privacyGate.SyncStateAsync(initialPrivacy, ct).ConfigureAwait(false);
        }

        try
        {
            var meResp = await _rpcClient.GetMeAsync(ct).ConfigureAwait(false);
            ApplyGetMeResponse(meResp);
            await _privacyGate.SyncStateAsync(PrivacyRecord.FromProto(meResp.Privacy), ct).ConfigureAwait(false);
        }
        catch (GuildRpcException ex) when (ex.IsPrivacyAckRequired)
        {
            if (!_privacyGate.IsBlockingWorkspace)
            {
                await _privacyGate.SyncStateAsync(new PrivacyRecord { CurrentVersion = 1, AckedVersion = 0, NeedsAck = true }, ct).ConfigureAwait(false);
            }
        }

        _streamClient = new StreamClient(new StreamClientOptions
        {
            HubBaseUri = hubUri,
            DeviceId = _deviceId,
            Language = GuildL10n.LocaleTag(Locale),
            Clock = _clock,
            AccessTokenProvider = _ => ValueTask.FromResult(_tokenVault.Load()?.AccessToken ?? string.Empty),
        });
        _streamClient.ConnectionStateChanged += (_, state) =>
        {
            HubStatus.UpdateConnectionState(state);
            if (state.Status == StreamConnectionStatus.Connected)
            {
                _ = FlushCrashReportsAndOutboxAsync();
            }
        };
        _streamClient.WelcomeReceived += (_, welcome) => _ = OnWelcomeAsync(welcome);
        _streamClient.FrameReceived += (_, frame) => OnStreamFrame(frame);
        _streamClient.DeviceRevoked += (_, _) => _ = SignOutAsync();

        await _streamClient.StartAsync(ct).ConfigureAwait(false);
        // Dev Plan §2.7: subscribe only to `me` while Privacy Notice Gate is blocking; other topics wait until ack.
        _meSubscription = await _streamClient.AcquireSubscriptionAsync("me", 0, ct).ConfigureAwait(false);

        IsAuthenticated = true;
        PrivacyStateChanged?.Invoke(this, EventArgs.Empty);

        if (!IsPrivacyBlocked)
        {
            await OnPrivacyGateChangedAsync().ConfigureAwait(false);
        }
    }

    private void ApplyGetMeResponse(GetMeResponse meResp)
    {
        if (meResp.Member is not null)
        {
            CurrentMember = new MemberRecord
            {
                Id = meResp.Member.Id,
                Name = meResp.Member.Name,
                Status = ProtoEnumName.Get(meResp.Member.Status),
                Language = meResp.Member.Language,
                IsOwner = meResp.IsOwner || meResp.Member.IsOwner,
            };
            if (!string.IsNullOrEmpty(meResp.Member.Language))
            {
                Locale = GuildL10n.NormalizeLocale(meResp.Member.Language);
            }
        }

        IsAdmin = meResp.IsOwner || meResp.Roles.Any(r => r.Role is Role.Admin or Role.SuperAdmin);
        _memberCrashReportsEnabled = meResp.CrashReports;
        _adminCrashReportsEnabled = meResp.CrashReportsAdminEnabled;
        CrashReporter.UpdateSwitches(_memberCrashReportsEnabled, _adminCrashReportsEnabled);
    }

    private async Task OnWelcomeAsync(Welcome welcome)
    {
        _clock.SyncServerTime(welcome.ServerTime);
        HubStatus.ApplyServerFrame(new ServerFrame { Welcome = welcome });
        if (welcome.Privacy is not null && _privacyGate is not null)
        {
            await _privacyGate.SyncStateAsync(PrivacyRecord.FromProto(welcome.Privacy)).ConfigureAwait(false);
        }
    }

    private void OnStreamFrame(ServerFrame frame)
    {
        HubStatus.ApplyServerFrame(frame);

        if (frame.FrameCase is ServerFrame.FrameOneofCase.Snapshot or ServerFrame.FrameOneofCase.Event or ServerFrame.FrameOneofCase.Batch or ServerFrame.FrameOneofCase.Resync)
        {
            var nextMe = MeReducer.Reduce(_meState, frame);
            if (!ReferenceEquals(nextMe, _meState) && nextMe.LastOutcome is ReducerOutcome.Snapshot or ReducerOutcome.Applied)
            {
                var prevVersion = _meState.Privacy?.CurrentVersion ?? 0;
                MeState = nextMe;
                var newVersion = nextMe.Privacy?.CurrentVersion ?? 0;
                if (newVersion > prevVersion && _privacyGate is not null)
                {
                    _ = _privacyGate.HandlePublishedNoticeVersionAsync(newVersion);
                }
            }
        }
    }

    private async Task OnPrivacyGateChangedAsync()
    {
        if (!IsAuthenticated || IsPrivacyBlocked)
        {
            return;
        }

        if (IsAdmin && _streamClient is not null && _hubSubscription is null)
        {
            _hubSubscription = await _streamClient.AcquireSubscriptionAsync("hub", 0).ConfigureAwait(false);
        }

        if (_pendingDeepLink is { } route)
        {
            _pendingDeepLink = null;
            DeepLinkDispatched?.Invoke(this, route);
        }
    }

    private async Task FlushCrashReportsAndOutboxAsync()
    {
        var tokens = _tokenVault.Load();
        if (tokens is null || _rpcClient is null)
        {
            return;
        }

        try
        {
            await CrashReporter.FlushPendingAsync(_rpcClient.HubBaseUri, tokens.AccessToken).ConfigureAwait(false);
        }
        catch (Exception)
        {
            // Retry on next launch or reconnect.
        }

        try
        {
            await _outboxStore.FlushAsync(async (item, ct) =>
            {
                await _rpcClient.SendMessageAsync(new SendMessageRequest
                {
                    Thread = item.ThreadId,
                    ClientMsgId = item.ClientMsgId,
                    Text = item.Text,
                    Mode = string.Equals(item.Mode, "MESSAGE_MODE_STEER", StringComparison.Ordinal)
                        ? MessageMode.Steer
                        : MessageMode.Queue,
                }, ct).ConfigureAwait(false);
            }).ConfigureAwait(false);
        }
        catch (Exception)
        {
            // Keep remaining items queued in strict FIFO order.
        }
    }

    /// <summary>Routes a <c>guildhall://</c> deep link, queuing it until signed in and past the Privacy Gate.</summary>
    public void RouteDeepLink(DeepLinkRoute route)
    {
        ArgumentNullException.ThrowIfNull(route);
        if (!IsAuthenticated || IsPrivacyBlocked)
        {
            _pendingDeepLink = route;
            return;
        }

        DeepLinkDispatched?.Invoke(this, route);
    }

    /// <summary>Builds a live snapshot for the reusable <c>WhatIsRecordedCard</c> in Settings / Ledger.</summary>
    public WhatIsRecordedSnapshot BuildWhatIsRecordedSnapshot()
    {
        var notice = _privacyGate?.Notice;
        var privacy = _privacyGate?.Privacy;
        return new WhatIsRecordedSnapshot(
            NoticeVersion: privacy?.CurrentVersion ?? notice?.Version ?? 1,
            AckedVersion: privacy?.AckedVersion ?? 0,
            AckedAtMs: _privacyGate?.AckedAtMs,
            NoticeTextEn: notice?.TextEn ?? string.Empty,
            NoticeTextZh: notice?.TextZh ?? string.Empty,
            PromptRetentionDays: _promptRetentionDays,
            ActiveTimeEnabled: true,
            MemberCrashReportsEnabled: _memberCrashReportsEnabled,
            AdminCrashReportsEnabled: _adminCrashReportsEnabled,
            DiagnosticsRetentionDays: _diagnosticsRetentionDays);
    }

    public async Task SignOutAsync()
    {
        if (_rpcClient is not null)
        {
            try
            {
                await _rpcClient.LogoutAsync().ConfigureAwait(false);
            }
            catch (Exception)
            {
                _tokenVault.Clear();
            }
        }
        else
        {
            _tokenVault.Clear();
        }

        await TearDownConnectionAsync().ConfigureAwait(false);
        CurrentMember = null;
        IsAdmin = false;
        IsAuthenticated = false;
    }

    private async Task TearDownConnectionAsync()
    {
        if (_meSubscription is not null)
        {
            await _meSubscription.DisposeAsync().ConfigureAwait(false);
            _meSubscription = null;
        }

        if (_hubSubscription is not null)
        {
            await _hubSubscription.DisposeAsync().ConfigureAwait(false);
            _hubSubscription = null;
        }

        if (_streamClient is not null)
        {
            await _streamClient.DisposeAsync().ConfigureAwait(false);
            _streamClient = null;
        }

        _rpcClient?.Dispose();
        _rpcClient = null;
    }

    private static void LoadPackagedReswCatalogs()
    {
        var candidates = new[]
        {
            Path.Combine(AppContext.BaseDirectory, "L10n", "Gen", "Strings"),
            Path.Combine(AppContext.BaseDirectory, "Strings"),
        };

        foreach (var dir in candidates)
        {
            if (Directory.Exists(dir))
            {
                GuildL10n.Shared.LoadReswDirectory(dir);
                break;
            }
        }
    }

    public async ValueTask DisposeAsync()
    {
        await TearDownConnectionAsync().ConfigureAwait(false);
        CrashReporter.Dispose();
        _cacheStore.Dispose();
        _crashHttpClient.Dispose();
    }
}
