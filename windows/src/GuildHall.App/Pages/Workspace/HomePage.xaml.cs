// P02 Home WinUI 3 page code-behind (WP-152).

using GuildHall.App.Services;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.Net;
using GuildHall.Core.ViewModels.Workspace;
using GuildHall.Design.Controls;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace GuildHall.App.Pages.Workspace;

public sealed record HomeJobDisplayRow(
    string JobId,
    string Title,
    string MetaLine,
    string RouteLabel,
    string StateAndEta,
    string OpenLabel);

public sealed record HomeThreadDisplayRow(
    string ThreadId,
    string Title,
    string Subtitle,
    string OpenLabel);

public sealed record HomeNotificationDisplayRow(
    string NotificationId,
    string Title,
    string Detail);

/// <summary>P02 Home workspace page with live "My jobs" strip, dynamic window banner, and active threads.</summary>
public sealed partial class HomePage : UserControl, IWorkspacePage
{
    private readonly AppSession _session;
    private readonly HomeViewModel _vm;
    private StreamSubscriptionHandle? _buildqSub;

    public HomePage(AppSession session, IWorkspaceRpcClient? rpcOverride = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        var rpc = rpcOverride ?? WorkspaceRpcFactory.Create(session);
        _vm = new HomeViewModel(rpc, session.HubStatus);
        _vm.CurrentMember = session.CurrentMember;

        InitializeComponent();

        _vm.PropertyChanged += OnViewModelPropertyChanged;
        _session.HubStatus.PropertyChanged += OnHubStatusChanged;
        Loaded += OnLoaded;
        Unloaded += OnUnloaded;

        RefreshLocalization();
    }

    public HomeViewModel ViewModel => _vm;

    private async void OnLoaded(object sender, RoutedEventArgs e)
    {
        await OnNavigatedToAsync(null);
    }

    private async void OnUnloaded(object sender, RoutedEventArgs e)
    {
        await OnNavigatedFromAsync();
    }

    public async Task OnNavigatedToAsync(DeepLinkRoute? route)
    {
        _vm.CurrentMember = _session.CurrentMember;
        if (_session.StreamClient is not null)
        {
            _session.StreamClient.FrameReceived -= OnStreamFrameReceived;
            _session.StreamClient.FrameReceived += OnStreamFrameReceived;
            _buildqSub ??= await _session.StreamClient.AcquireSubscriptionAsync("buildq", 0);
        }

        await _vm.RefreshAsync();
        DispatcherQueue.TryEnqueue(RefreshLocalization);
    }

    public async Task OnNavigatedFromAsync()
    {
        if (_session.StreamClient is not null)
        {
            _session.StreamClient.FrameReceived -= OnStreamFrameReceived;
        }

        if (_buildqSub is not null)
        {
            await _buildqSub.DisposeAsync();
            _buildqSub = null;
        }
    }

    public void RefreshLocalization()
    {
        var locale = _session.Locale;

        GreetingText.Text = _vm.GetGreeting(locale);
        SubtitleText.Text = WorkspaceL10n.Format(locale, "win.home.subtitle");
        NewThreadButton.Content = WorkspaceL10n.Format(locale, "win.home.quick.newThread");
        RefreshButton.Content = WorkspaceL10n.Format(locale, "common.refresh");
        BrowseProjectsButton.Content = WorkspaceL10n.Format(locale, "win.home.quick.projects");
        OpenBuildWorkspaceButton.Content = WorkspaceL10n.Format(locale, "win.home.quick.buildWorkspace");
        OpenInboxButton.Content = WorkspaceL10n.Format(locale, "win.home.quick.inbox");

        UnreadBadgeChip.Label = WorkspaceL10n.Format(locale, "inbox.unread.count", ("n", _vm.UnreadNotificationCount));
        UnreadBadgeChip.Tone = _vm.UnreadNotificationCount > 0 ? Core.Stores.StatusChipTone.Warning : Core.Stores.StatusChipTone.Neutral;

        // Dynamic V6 exclusive-window banner
        var banner = _vm.GetWindowBanner(locale);
        if (banner is not null)
        {
            WindowBannerBorder.Visibility = Visibility.Visible;
            WindowHeadlineText.Text = banner.HeadlineText;
            WindowRangeChip.Label = banner.ScheduleRangeText ?? banner.StartTime;
            if (!string.IsNullOrEmpty(banner.CountdownBadgeText))
            {
                WindowCountdownChip.Label = banner.CountdownBadgeText;
                WindowCountdownChip.Visibility = Visibility.Visible;
            }
            else
            {
                WindowCountdownChip.Visibility = Visibility.Collapsed;
            }

            if (!string.IsNullOrEmpty(banner.StartedByAttribution))
            {
                WindowManualByText.Text = banner.StartedByAttribution;
                WindowManualByText.Visibility = Visibility.Visible;
            }
            else
            {
                WindowManualByText.Visibility = Visibility.Collapsed;
            }
        }
        else
        {
            WindowBannerBorder.Visibility = Visibility.Collapsed;
        }

        // My jobs live strip
        MyJobsHeadingText.Text = WorkspaceL10n.Format(locale, "home.myBuilds");
        var openLabel = WorkspaceL10n.Format(locale, "common.open");
        var jobRows = _vm.GetMyJobRows(locale).Select(r =>
        {
            var metaParts = new[] { r.ProjectName, r.KindLabel, r.WindowWaitText, r.ManualWindowAttribution }
                .Where(static s => !string.IsNullOrWhiteSpace(s));
            var stateEta = string.IsNullOrEmpty(r.EtaText) ? r.StateLabel : $"{r.StateLabel} · {r.EtaText}";
            return new HomeJobDisplayRow(r.Id, r.Title, string.Join(" · ", metaParts), r.RouteLabel, stateEta, openLabel);
        }).ToArray();

        MyJobsRepeater.ItemsSource = jobRows;
        MyJobsEmptyText.Text = WorkspaceL10n.Format(locale, "win.home.myJobs.empty");
        MyJobsEmptyText.Visibility = jobRows.Length == 0 ? Visibility.Visible : Visibility.Collapsed;

        // Active threads
        ActiveThreadsHeadingText.Text = WorkspaceL10n.Format(locale, "home.activeThreads");
        FilterAllButton.Content = WorkspaceL10n.Format(locale, "win.home.threads.all");
        FilterSharedButton.Content = WorkspaceL10n.Format(locale, "win.home.threads.shared");
        FilterPrivateButton.Content = WorkspaceL10n.Format(locale, "win.home.threads.private");

        var threadRows = _vm.GetFilteredActiveThreads().Select(t =>
        {
            var vis = t.Visibility == ProtoEnumName.Get(ThreadVisibility.Private)
                ? WorkspaceL10n.Format(locale, "win.thread.privateBadge")
                : WorkspaceL10n.Format(locale, "win.thread.sharedBadge");
            var proj = _vm.GetProjectName(t.ProjectId);
            var sub = string.Join(" · ", new[] { proj, vis, t.Status }.Where(static s => !string.IsNullOrWhiteSpace(s)));
            return new HomeThreadDisplayRow(t.Id, string.IsNullOrWhiteSpace(t.Title) ? t.Id : t.Title, sub, openLabel);
        }).ToArray();

        ThreadsRepeater.ItemsSource = threadRows;
        ThreadsStateHost.Locale = locale;
        if (_vm.IsLoading && threadRows.Length == 0)
        {
            ThreadsStateHost.State = FourStateMode.Loading;
        }
        else if (!string.IsNullOrEmpty(_vm.ErrorMessage) && threadRows.Length == 0)
        {
            ThreadsStateHost.ErrorMessage = _vm.ErrorMessage;
            ThreadsStateHost.State = FourStateMode.Error;
        }
        else if (threadRows.Length == 0)
        {
            ThreadsStateHost.EmptyTitle = WorkspaceL10n.Format(locale, "home.activeThreads");
            ThreadsStateHost.EmptyMessage = WorkspaceL10n.Format(locale, "home.empty");
            ThreadsStateHost.State = FourStateMode.Empty;
        }
        else
        {
            ThreadsStateHost.State = FourStateMode.Content;
        }

        // Recent notifications
        RecentActivityHeadingText.Text = WorkspaceL10n.Format(locale, "win.home.recentNotifications");
        var notifRows = _vm.RecentNotifications.Select(n => new HomeNotificationDisplayRow(
            n.Id,
            string.IsNullOrEmpty(n.TitleKey) ? n.Kind : WorkspaceL10n.Format(locale, n.TitleKey),
            $"{n.Kind} · {n.Ref}")).ToArray();
        RecentNotificationsRepeater.ItemsSource = notifRows;
        RecentActivityEmptyText.Text = WorkspaceL10n.Format(locale, "notifications.empty");
        RecentActivityEmptyText.Visibility = notifRows.Length == 0 ? Visibility.Visible : Visibility.Collapsed;
    }

    private void OnStreamFrameReceived(object? sender, ServerFrame frame)
    {
        _vm.ApplyServerFrame(frame);
        DispatcherQueue.TryEnqueue(RefreshLocalization);
    }

    private void OnViewModelPropertyChanged(object? sender, System.ComponentModel.PropertyChangedEventArgs e)
        => DispatcherQueue.TryEnqueue(RefreshLocalization);

    private void OnHubStatusChanged(object? sender, System.ComponentModel.PropertyChangedEventArgs e)
        => DispatcherQueue.TryEnqueue(RefreshLocalization);

    private async void OnRefreshClicked(object sender, RoutedEventArgs e) => await _vm.RefreshAsync();
    private async void OnRetryRequested(object? sender, EventArgs e) => await _vm.RefreshAsync();

    private void OnFilterAllClicked(object sender, RoutedEventArgs e) { _vm.ThreadFilter = HomeThreadFilter.All; RefreshLocalization(); }
    private void OnFilterSharedClicked(object sender, RoutedEventArgs e) { _vm.ThreadFilter = HomeThreadFilter.Shared; RefreshLocalization(); }
    private void OnFilterPrivateClicked(object sender, RoutedEventArgs e) { _vm.ThreadFilter = HomeThreadFilter.MyPrivate; RefreshLocalization(); }

    private void OnNewThreadClicked(object sender, RoutedEventArgs e) => _session.RouteDeepLink(DeepLinkRoute.Thread("new"));
    private void OnBrowseProjectsClicked(object sender, RoutedEventArgs e) => _session.RouteDeepLink(DeepLinkRoute.Project(string.Empty));
    private void OnOpenBuildWorkspaceClicked(object sender, RoutedEventArgs e) => _session.RouteDeepLink(DeepLinkRoute.Job(string.Empty));
    private void OnOpenInboxClicked(object sender, RoutedEventArgs e) => _session.RouteDeepLink(DeepLinkRoute.Inbox());

    private void OnOpenJobClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string jobId } && !string.IsNullOrEmpty(jobId))
        {
            _session.RouteDeepLink(DeepLinkRoute.Job(jobId));
        }
    }

    private void OnOpenThreadClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string threadId } && !string.IsNullOrEmpty(threadId))
        {
            _session.RouteDeepLink(DeepLinkRoute.Thread(threadId));
        }
    }
}
