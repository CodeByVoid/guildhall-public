// Main desktop window hosting the global header HubStatusIndicator and root gate:
// P01 Sign in -> V6 Privacy Notice Gate -> NavigationView Shell (WP-151).

using GuildHall.App.Pages;
using GuildHall.App.Services;
using GuildHall.App.Shell;
using GuildHall.Core.L10n;
using GuildHall.Core.Net;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace GuildHall.App;

/// <summary>Desktop window instance (multiple windows share one <see cref="AppSession"/> &amp; <c>StreamClient</c>).</summary>
public sealed partial class MainWindow : Window
{
    private readonly AppSession _session;
    private readonly WindowManager _windowManager;
    private readonly DeepLinkRoute? _initialRoute;

    private ShellPage? _shellPage;
    private SignInPage? _signInPage;
    private PrivacyNoticeGateView? _privacyGateView;

    public MainWindow(AppSession session, WindowManager windowManager, DeepLinkRoute? initialRoute = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        _windowManager = windowManager ?? throw new ArgumentNullException(nameof(windowManager));
        _initialRoute = initialRoute;

        InitializeComponent();
        ExtendsContentIntoTitleBar = false;

        HeaderHubStatusIndicator.Bind(_session.HubStatus, _session.Locale, _session.IsAdmin);
        HeaderHubStatusIndicator.OpenAdminHubRequested += (_, _) =>
        {
            _session.RouteDeepLink(DeepLinkRoute.AdminHub("health"));
        };

        _session.AuthStateChanged += OnSessionStateChanged;
        _session.PrivacyStateChanged += OnSessionStateChanged;
        _session.LocaleChanged += OnLocaleChanged;
        _session.HubStatus.PropertyChanged += OnHubStatusChanged;
        _session.DeepLinkDispatched += OnDeepLinkDispatched;

        Closed += OnWindowClosed;
        Activated += OnWindowActivated;

        ApplyLocalizedHeader();
        SyncRootContent();
    }

    public void SyncRootContent()
    {
        ApplyLocalizedHeader();

        if (!_session.IsAuthenticated)
        {
            _signInPage ??= new SignInPage(_session);
            _signInPage.RefreshLocalization();
            RootHost.Content = _signInPage;
            HeaderProfileChip.Visibility = Visibility.Collapsed;
            NewWindowButton.Visibility = Visibility.Collapsed;
            SignOutButton.Visibility = Visibility.Collapsed;
            return;
        }

        NewWindowButton.Visibility = Visibility.Visible;
        SignOutButton.Visibility = Visibility.Visible;
        UpdateProfileChip();

        // V6 Privacy Notice Gate covers the entire workspace before Home whenever acked < current.
        if (_session.IsPrivacyBlocked && _session.PrivacyGate is not null)
        {
            _privacyGateView ??= new PrivacyNoticeGateView(_session, _session.PrivacyGate);
            _privacyGateView.Refresh();
            RootHost.Content = _privacyGateView;
            return;
        }

        if (_shellPage is null)
        {
            _shellPage = new ShellPage(_session, _windowManager);
            if (_initialRoute is not null)
            {
                _shellPage.NavigateToDeepLink(_initialRoute);
            }
        }

        _shellPage.RefreshLocalization();
        RootHost.Content = _shellPage;
    }

    private void ApplyLocalizedHeader()
    {
        var l10n = GuildL10n.Shared;
        var locale = _session.Locale;

        var appName = l10n.Format(locale, "common.appName");
        Title = appName;
        AppTitleText.Text = appName;
        NewWindowButton.Content = l10n.Format(locale, "win.app.newWindow");
        LanguageToggleButton.Content = l10n.Format(locale, "win.app.switchLanguage");
        SignOutButton.Content = l10n.Format(locale, "win.app.signOut");

        HeaderHubStatusIndicator.UpdateContext(locale, _session.IsAdmin);
        UpdateProfileChip();
    }

    private void UpdateProfileChip()
    {
        if (!_session.IsAuthenticated)
        {
            HeaderProfileChip.Visibility = Visibility.Collapsed;
            return;
        }

        var (label, tooltip, tone) = _session.HubStatus.GetProfileChipPresentation(_session.Locale);
        HeaderProfileChip.Label = label;
        HeaderProfileChip.Tone = tone;
        ToolTipService.SetToolTip(HeaderProfileChip, tooltip);
        HeaderProfileChip.Visibility = Visibility.Visible;
    }

    private void OnSessionStateChanged(object? sender, EventArgs e)
        => DispatcherQueue.TryEnqueue(SyncRootContent);

    private void OnLocaleChanged(object? sender, GuildLocale locale)
        => DispatcherQueue.TryEnqueue(() =>
        {
            ApplyLocalizedHeader();
            _signInPage?.RefreshLocalization();
            _privacyGateView?.Refresh();
            _shellPage?.RefreshLocalization();
        });

    private void OnHubStatusChanged(object? sender, System.ComponentModel.PropertyChangedEventArgs e)
        => DispatcherQueue.TryEnqueue(UpdateProfileChip);

    private void OnDeepLinkDispatched(object? sender, DeepLinkRoute route)
        => DispatcherQueue.TryEnqueue(() =>
        {
            SyncRootContent();
            _shellPage?.NavigateToDeepLink(route);
        });

    private void OnWindowActivated(object sender, WindowActivatedEventArgs args)
    {
        if (args.WindowActivationState != WindowActivationState.Deactivated && _session.PrivacyGate is not null)
        {
            _ = _session.PrivacyGate.OnAppForegroundAsync();
        }
    }

    private void OnNewWindowClicked(object sender, RoutedEventArgs e)
        => _windowManager.OpenWindow(DeepLinkRoute.Home());

    private void OnLanguageToggleClicked(object sender, RoutedEventArgs e)
        => _session.ToggleLocale();

    private async void OnSignOutClicked(object sender, RoutedEventArgs e)
        => await _session.SignOutAsync();

    private void OnWindowClosed(object sender, WindowEventArgs args)
    {
        _session.AuthStateChanged -= OnSessionStateChanged;
        _session.PrivacyStateChanged -= OnSessionStateChanged;
        _session.LocaleChanged -= OnLocaleChanged;
        _session.HubStatus.PropertyChanged -= OnHubStatusChanged;
        _session.DeepLinkDispatched -= OnDeepLinkDispatched;
        _ = _shellPage?.DisposeSubscriptionsAsync();
    }
}
