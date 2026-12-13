// Multi-window desktop manager sharing ONE AppSession and ONE StreamClient WebSocket across all windows
// (Dev Plan §8.3, WP-151).

using GuildHall.Core.Net;

namespace GuildHall.App.Services;

/// <summary>Tracks all open WinUI 3 desktop windows and dispatches deep links cleanly.</summary>
public sealed class WindowManager
{
    private readonly AppSession _session;
    private readonly List<MainWindow> _windows = new();

    public WindowManager(AppSession session)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
    }

    public IReadOnlyList<MainWindow> OpenWindows => _windows;
    public MainWindow? PrimaryWindow => _windows.FirstOrDefault();

    public MainWindow OpenWindow(DeepLinkRoute? initialRoute = null)
    {
        var window = new MainWindow(_session, this, initialRoute);
        window.Closed += (_, _) => _windows.Remove(window);
        _windows.Add(window);
        window.Activate();
        return window;
    }

    public void DispatchDeepLink(DeepLinkRoute route)
    {
        ArgumentNullException.ThrowIfNull(route);
        if (_windows.Count == 0)
        {
            OpenWindow(route);
            return;
        }

        var target = _windows[0];
        target.Activate();
        _session.RouteDeepLink(route);
    }
}
