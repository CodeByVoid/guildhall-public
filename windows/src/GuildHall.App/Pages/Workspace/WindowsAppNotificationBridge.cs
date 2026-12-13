// Windows App SDK AppNotificationManager toast bridge for P30 Notifications (WP-155).
// Spec: Dev Plan §8.7 ("Windows App SDK AppNotificationManager"), §22 WP-155.

using GuildHall.Core.Net;
using GuildHall.Core.ViewModels.Workspace;
using Microsoft.Windows.AppNotifications;
using Microsoft.Windows.AppNotifications.Builder;

namespace GuildHall.App.Pages.Workspace;

/// <summary>
/// Platform <see cref="ILocalNotificationBridge"/> backed by Windows App SDK
/// <see cref="AppNotificationManager"/> with <c>guildhall://</c> deep-link activation.
/// </summary>
public sealed class WindowsAppNotificationBridge : ILocalNotificationBridge
{
    public static WindowsAppNotificationBridge Shared { get; } = new();

    private readonly object _gate = new();
    private bool _registered;

    private WindowsAppNotificationBridge()
    {
    }

    public event EventHandler<DeepLinkRoute>? DeepLinkActivated;

    public bool IsSupported
    {
        get
        {
            try
            {
                return AppNotificationManager.IsSupported();
            }
            catch (Exception)
            {
                return false;
            }
        }
    }

    public void EnsureRegistered()
    {
        lock (_gate)
        {
            if (_registered || !IsSupported) return;
            try
            {
                var manager = AppNotificationManager.Default;
                manager.NotificationInvoked += OnNotificationInvoked;
                manager.Register();
                _registered = true;
            }
            catch (Exception)
            {
                _registered = false;
            }
        }
    }

    public Task PostAsync(LocalNotificationPayload payload, CancellationToken ct = default)
    {
        ArgumentNullException.ThrowIfNull(payload);
        ct.ThrowIfCancellationRequested();

        if (!IsSupported) return Task.CompletedTask;
        EnsureRegistered();

        try
        {
            var builder = new AppNotificationBuilder()
                .AddArgument("deepLink", payload.DeepLink)
                .AddArgument("notificationId", payload.Id)
                .AddText(payload.Title)
                .AddText(payload.Body);

            if (payload.Severity == LocalNotificationSeverity.Critical)
            {
                builder.SetScenario(AppNotificationScenario.Urgent);
            }

            var notification = builder.BuildNotification();
            notification.Tag = payload.Id.Length > 16 ? payload.Id[^16..] : payload.Id;
            notification.Group = string.IsNullOrWhiteSpace(payload.Kind) ? "guildhall" : payload.Kind;
            AppNotificationManager.Default.Show(notification);
        }
        catch (Exception)
        {
            // Unpackaged/headless contexts without registered AUMID degrade cleanly.
        }

        return Task.CompletedTask;
    }

    private void OnNotificationInvoked(AppNotificationManager sender, AppNotificationActivatedEventArgs args)
    {
        if (args.Arguments.TryGetValue("deepLink", out var link)
            && DeepLinkRouter.Parse(link) is { } route)
        {
            DeepLinkActivated?.Invoke(this, route);
        }
    }
}
