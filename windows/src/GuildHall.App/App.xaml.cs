// WinUI 3 Application entry point handling `guildhall://` protocol activation,
// Windows CrashReporter wiring (§8.13), PowerManager suspend/resume (§8.7),
// and multi-window coordination sharing ONE StreamClient (WP-151).

using GuildHall.App.Services;
using GuildHall.Core.Net;
using Microsoft.UI.Xaml;
using Microsoft.Windows.AppLifecycle;
using Windows.ApplicationModel.Activation;

namespace GuildHall.App;

/// <summary>Guild Hall Windows desktop WinUI 3 application.</summary>
public sealed partial class App : Application
{
    private AppSession? _session;
    private WindowManager? _windowManager;

    public App()
    {
        InitializeComponent();
        UnhandledException += OnAppUnhandledException;
    }

    public static AppSession? CurrentSession => (Current as App)?._session;

    protected override void OnLaunched(Microsoft.UI.Xaml.LaunchActivatedEventArgs args)
    {
        _session ??= new AppSession();
        _windowManager ??= new WindowManager(_session);

        var initialRoute = ExtractProtocolRoute(AppInstance.GetCurrent().GetActivatedEventArgs());
        AppInstance.GetCurrent().Activated += OnAppInstanceActivated;

        var window = _windowManager.OpenWindow(initialRoute);
        _ = BootstrapSessionAsync(window, initialRoute);
    }

    private async Task BootstrapSessionAsync(MainWindow window, DeepLinkRoute? initialRoute)
    {
        if (_session is null)
        {
            return;
        }

        if (initialRoute is not null)
        {
            _session.RouteDeepLink(initialRoute);
        }

        try
        {
            await _session.TryRestoreSessionAsync().ConfigureAwait(false);
        }
        catch (Exception)
        {
            // Fall back cleanly to P01 Sign in when stored tokens are expired or unreachable.
        }

        window.DispatcherQueue.TryEnqueue(window.SyncRootContent);
    }

    private void OnAppInstanceActivated(object? sender, AppActivationArguments args)
    {
        var route = ExtractProtocolRoute(args);
        if (route is null || _windowManager is null)
        {
            return;
        }

        var target = _windowManager.PrimaryWindow;
        if (target is not null)
        {
            target.DispatcherQueue.TryEnqueue(() => _windowManager.DispatchDeepLink(route));
        }
    }

    private static DeepLinkRoute? ExtractProtocolRoute(AppActivationArguments? args)
    {
        if (args?.Kind == ExtendedActivationKind.Protocol && args.Data is IProtocolActivatedEventArgs protocolArgs)
        {
            return DeepLinkRouter.Parse(protocolArgs.Uri);
        }

        return null;
    }

    private void OnAppUnhandledException(object sender, Microsoft.UI.Xaml.UnhandledExceptionEventArgs e)
    {
        if (e.Exception is not null && _session is not null)
        {
            // Dev Plan §8.13: stack text ONLY (never memory dumps); discarded immediately if opted out.
            _session.CrashReporter.CaptureException(e.Exception, "UNHANDLED_WINUI");
        }
    }
}
