// P30 Notifications WinUI 3 page code-behind (WP-155):
// Focus Hold presets with P0/critical bypass, per-category channel preferences,
// history filter tabs, and Windows AppNotificationManager toast bridge.

using GuildHall.App.Services;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.Net;
using GuildHall.Core.Stores;
using GuildHall.Core.ViewModels.Workspace;
using GuildHall.Design.Controls;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace GuildHall.App.Pages.Workspace;

public sealed record NotificationPrefDisplayRow(
    string Kind,
    bool Push,
    bool Feishu,
    bool InApp,
    string PushTag,
    string FeishuTag,
    string InAppTag,
    string PushLabel,
    string FeishuLabel,
    string InAppLabel);

/// <summary>P30 Notifications workspace page (WP-155).</summary>
public sealed partial class NotificationsPage : UserControl, IWorkspacePage
{
    private readonly AppSession _session;
    private readonly NotificationsViewModel _vm;

    public NotificationsPage(
        AppSession session,
        IWorkspaceRpcClient? rpcOverride = null,
        ILocalNotificationBridge? bridgeOverride = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        var bridge = bridgeOverride ?? WindowsAppNotificationBridge.Shared;
        _vm = new NotificationsViewModel(rpcOverride ?? WorkspaceRpcFactory.Create(session), bridge);

        InitializeComponent();

        _vm.PropertyChanged += (_, _) => DispatcherQueue.TryEnqueue(RefreshLocalization);
        Loaded += async (_, _) => await OnNavigatedToAsync(null);
        RefreshLocalization();
    }

    public NotificationsViewModel ViewModel => _vm;

    public async Task OnNavigatedToAsync(DeepLinkRoute? route)
    {
        await _vm.LoadAsync();
        DispatcherQueue.TryEnqueue(RefreshLocalization);
    }

    public Task OnNavigatedFromAsync() => Task.CompletedTask;

    public void RefreshLocalization()
    {
        var locale = _session.Locale;

        TitleText.Text = WorkspaceL10n.Format(locale, "page.p30.title");
        UnreadChip.Label = WorkspaceL10n.Format(locale, "inbox.unread.count", ("n", _vm.UnreadCount));
        UnreadChip.Tone = _vm.UnreadCount > 0 ? StatusChipTone.Warning : StatusChipTone.Neutral;

        MarkAllReadButton.Content = WorkspaceL10n.Format(locale, "notifications.markAllRead");
        RefreshButton.Content = WorkspaceL10n.Format(locale, "common.refresh");

        // Focus Hold
        FocusHeadingText.Text = WorkspaceL10n.Format(locale, "win.notifications.focus.title");
        FocusSubtitleText.Text = WorkspaceL10n.Format(locale, "win.notifications.focus.subtitle");
        FocusStatusChip.Label = _vm.FormatFocusStatus(locale);
        FocusStatusChip.Tone = _vm.IsFocusHoldActive() ? StatusChipTone.Warning : StatusChipTone.Neutral;

        Focus30mButton.Content = WorkspaceL10n.Format(locale, "win.notifications.focus.preset.30m");
        Focus1hButton.Content = WorkspaceL10n.Format(locale, "win.notifications.focus.preset.1h");
        Focus2hButton.Content = WorkspaceL10n.Format(locale, "win.notifications.focus.preset.2h");
        FocusTomorrowButton.Content = WorkspaceL10n.Format(locale, "win.notifications.focus.preset.tomorrow");
        FocusClearButton.Content = WorkspaceL10n.Format(locale, "win.notifications.focus.preset.clear");

        // Preferences
        PrefsHeadingText.Text = WorkspaceL10n.Format(locale, "win.notifications.prefs.title");
        SavePrefsButton.Content = WorkspaceL10n.Format(locale, "common.save");
        SavePrefsButton.IsEnabled = !_vm.IsSavingPreferences;
        PrefsSavedText.Text = WorkspaceL10n.Format(locale, "win.notifications.prefs.saved");
        PrefsSavedText.Visibility = _vm.PreferencesSavedBanner ? Visibility.Visible : Visibility.Collapsed;

        var pushLabel = WorkspaceL10n.Format(locale, "win.notifications.prefs.push");
        var feishuLabel = WorkspaceL10n.Format(locale, "win.notifications.prefs.feishu");
        var inAppLabel = WorkspaceL10n.Format(locale, "win.notifications.prefs.inApp");
        PrefsRepeater.ItemsSource = _vm.Preferences.Select(p => new NotificationPrefDisplayRow(
            Kind: p.Kind,
            Push: p.Push,
            Feishu: p.Feishu,
            InApp: p.InApp,
            PushTag: $"{p.Kind}|push",
            FeishuTag: $"{p.Kind}|feishu",
            InAppTag: $"{p.Kind}|inapp",
            PushLabel: pushLabel,
            FeishuLabel: feishuLabel,
            InAppLabel: inAppLabel)).ToArray();

        // History Filters
        FilterAllButton.Content = WorkspaceL10n.Format(locale, "win.notifications.filter.all");
        FilterUnreadButton.Content = WorkspaceL10n.Format(locale, "win.notifications.filter.unread");
        FilterHeldButton.Content = WorkspaceL10n.Format(locale, "win.notifications.filter.held");
        FilterCriticalButton.Content = WorkspaceL10n.Format(locale, "win.notifications.filter.critical");

        var unreadEnum = ProtoEnumName.Get(NotificationState.Unread);
        var markReadLabel = WorkspaceL10n.Format(locale, "inbox.markRead");
        var openLabel = WorkspaceL10n.Format(locale, "common.open");
        var rows = _vm.FilteredNotifications.Select(n => new InboxNotificationDisplayRow(
            NotificationId: n.Id,
            Title: string.IsNullOrEmpty(n.TitleKey) ? n.Kind : WorkspaceL10n.Format(locale, n.TitleKey),
            Detail: $"{n.Kind} · {n.State} · {n.Ref}",
            MarkReadLabel: markReadLabel,
            MarkReadVisibility: n.State == unreadEnum ? Visibility.Visible : Visibility.Collapsed,
            OpenLabel: openLabel)).ToArray();

        HistoryRepeater.ItemsSource = rows;
        NotificationsStateHost.Locale = locale;
        if (_vm.IsLoading && rows.Length == 0)
        {
            NotificationsStateHost.State = FourStateMode.Loading;
        }
        else if (!string.IsNullOrEmpty(_vm.ErrorMessage) && rows.Length == 0)
        {
            NotificationsStateHost.ErrorMessage = _vm.ErrorMessage;
            NotificationsStateHost.State = FourStateMode.Error;
        }
        else if (rows.Length == 0)
        {
            NotificationsStateHost.EmptyTitle = WorkspaceL10n.Format(locale, "page.p30.title");
            NotificationsStateHost.EmptyMessage = WorkspaceL10n.Format(locale, "notifications.empty");
            NotificationsStateHost.State = FourStateMode.Empty;
        }
        else
        {
            NotificationsStateHost.State = FourStateMode.Content;
        }
    }

    private async void OnRefreshClicked(object sender, RoutedEventArgs e) => await _vm.LoadAsync();
    private async void OnRetryRequested(object? sender, EventArgs e) => await _vm.LoadAsync();
    private async void OnMarkAllReadClicked(object sender, RoutedEventArgs e) => await _vm.MarkAllReadAsync();

    private async void OnFocus30mClicked(object sender, RoutedEventArgs e) => await _vm.ApplyFocusPresetAsync(FocusHoldPreset.ThirtyMinutes);
    private async void OnFocus1hClicked(object sender, RoutedEventArgs e) => await _vm.ApplyFocusPresetAsync(FocusHoldPreset.OneHour);
    private async void OnFocus2hClicked(object sender, RoutedEventArgs e) => await _vm.ApplyFocusPresetAsync(FocusHoldPreset.TwoHours);
    private async void OnFocusTomorrowClicked(object sender, RoutedEventArgs e) => await _vm.ApplyFocusPresetAsync(FocusHoldPreset.UntilTomorrow);
    private async void OnFocusClearClicked(object sender, RoutedEventArgs e) => await _vm.ApplyFocusPresetAsync(FocusHoldPreset.Clear);

    private void OnPrefToggleClicked(object sender, RoutedEventArgs e)
    {
        if (sender is CheckBox { Tag: string tag } cb)
        {
            var parts = tag.Split('|', 2);
            if (parts.Length == 2)
            {
                var enabled = cb.IsChecked == true;
                switch (parts[1])
                {
                    case "push": _vm.TogglePreference(parts[0], push: enabled); break;
                    case "feishu": _vm.TogglePreference(parts[0], feishu: enabled); break;
                    case "inapp": _vm.TogglePreference(parts[0], inApp: enabled); break;
                }
            }
        }
    }

    private async void OnSavePrefsClicked(object sender, RoutedEventArgs e) => await _vm.SavePreferencesAsync();

    private void OnFilterAllClicked(object sender, RoutedEventArgs e) { _vm.HistoryFilter = NotificationHistoryFilter.All; RefreshLocalization(); }
    private void OnFilterUnreadClicked(object sender, RoutedEventArgs e) { _vm.HistoryFilter = NotificationHistoryFilter.Unread; RefreshLocalization(); }
    private void OnFilterHeldClicked(object sender, RoutedEventArgs e) { _vm.HistoryFilter = NotificationHistoryFilter.Held; RefreshLocalization(); }
    private void OnFilterCriticalClicked(object sender, RoutedEventArgs e) { _vm.HistoryFilter = NotificationHistoryFilter.Critical; RefreshLocalization(); }

    private async void OnMarkReadClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string id } && !string.IsNullOrEmpty(id))
        {
            await _vm.MarkReadAsync(id);
        }
    }

    private void OnOpenNotificationClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string id } && !string.IsNullOrEmpty(id))
        {
            var notif = _vm.Notifications.FirstOrDefault(n => n.Id == id);
            if (notif is not null)
            {
                _session.RouteDeepLink(InboxViewModel.ResolveRoute(notif));
            }
        }
    }
}
