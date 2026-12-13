// P12 Runs history WinUI 3 page code-behind (WP-154):
// Multi-axis filters (search, state, route, kind), pagination, and Cancel own active jobs.

using GuildHall.App.Services;
using GuildHall.Core.L10n;
using GuildHall.Core.Net;
using GuildHall.Core.ViewModels.Workspace;
using GuildHall.Design.Controls;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace GuildHall.App.Pages.Workspace;

public sealed record RunsHistoryDisplayRow(
    string TargetKey,
    string JobId,
    string Title,
    string MetaLine,
    string RouteLabel,
    string StateLabel,
    string SigningBadge,
    Visibility SigningVisibility,
    string CancelLabel,
    Visibility CancelVisibility,
    string OpenLabel);

/// <summary>P12 Runs and builds history page (WP-154).</summary>
public sealed partial class RunsHistoryPage : UserControl, IWorkspacePage
{
    private readonly AppSession _session;
    private readonly RunsHistoryViewModel _vm;
    private bool _suppressSelection;

    public RunsHistoryPage(AppSession session, IWorkspaceRpcClient? rpcOverride = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        _vm = new RunsHistoryViewModel(rpcOverride ?? WorkspaceRpcFactory.Create(session), session.HubStatus);
        _vm.CurrentMember = session.CurrentMember;

        InitializeComponent();

        _vm.PropertyChanged += (_, _) => DispatcherQueue.TryEnqueue(RefreshLocalization);
        Loaded += async (_, _) => await OnNavigatedToAsync(null);
        RefreshLocalization();
    }

    public RunsHistoryViewModel ViewModel => _vm;

    public async Task OnNavigatedToAsync(DeepLinkRoute? route)
    {
        _vm.CurrentMember = _session.CurrentMember;
        await _vm.LoadAsync();
        DispatcherQueue.TryEnqueue(RefreshLocalization);
    }

    public Task OnNavigatedFromAsync() => Task.CompletedTask;

    public void RefreshLocalization()
    {
        var locale = _session.Locale;

        TitleText.Text = WorkspaceL10n.Format(locale, "page.p12.title");
        ClearFiltersButton.Content = WorkspaceL10n.Format(locale, "runs.history.filter.all");
        RefreshButton.Content = WorkspaceL10n.Format(locale, "common.refresh");
        SearchBox.PlaceholderText = WorkspaceL10n.Format(locale, "win.builds.history.searchPlaceholder");

        RebuildFilterCombos(locale);

        if (!string.IsNullOrEmpty(_vm.ErrorMessage))
        {
            ErrorBannerText.Text = _vm.ErrorMessage;
            ErrorBannerBorder.Visibility = Visibility.Visible;
        }
        else
        {
            ErrorBannerBorder.Visibility = Visibility.Collapsed;
        }

        var (rows, totalCount, page, totalPages) = _vm.GetPaginatedRows(locale);
        var openLabel = WorkspaceL10n.Format(locale, "common.open");
        var cancelLabel = WorkspaceL10n.Format(locale, "win.builds.history.cancelOwn");

        var displayRows = rows.Select(r =>
        {
            var metaParts = new[] { r.ProjectName, r.KindLabel, r.DurationText, r.CostText, r.Summary }
                .Where(static s => !string.IsNullOrWhiteSpace(s));
            var signingText = r.Signing?.WindowsProviderLabel ?? r.Signing?.SignedWithLine ?? string.Empty;
            var targetKey = r.Source == RunsHistorySourceKind.BuildJob && !string.IsNullOrEmpty(r.JobId)
                ? $"job:{r.JobId}"
                : $"run:{r.RunId ?? r.Id}";
            return new RunsHistoryDisplayRow(
                TargetKey: targetKey,
                JobId: r.JobId ?? string.Empty,
                Title: r.Title,
                MetaLine: string.Join(" · ", metaParts),
                RouteLabel: r.RouteLabel,
                StateLabel: r.StateLabel,
                SigningBadge: signingText,
                SigningVisibility: !string.IsNullOrEmpty(signingText) ? Visibility.Visible : Visibility.Collapsed,
                CancelLabel: cancelLabel,
                CancelVisibility: r.CanCancelOwnJob ? Visibility.Visible : Visibility.Collapsed,
                OpenLabel: openLabel);
        }).ToArray();

        HistoryRepeater.ItemsSource = displayRows;
        HistoryStateHost.Locale = locale;
        if (_vm.IsLoading && displayRows.Length == 0)
        {
            HistoryStateHost.State = FourStateMode.Loading;
        }
        else if (!string.IsNullOrEmpty(_vm.ErrorMessage) && displayRows.Length == 0)
        {
            HistoryStateHost.ErrorMessage = _vm.ErrorMessage;
            HistoryStateHost.State = FourStateMode.Error;
        }
        else if (displayRows.Length == 0)
        {
            HistoryStateHost.EmptyTitle = WorkspaceL10n.Format(locale, "page.p12.title");
            HistoryStateHost.EmptyMessage = WorkspaceL10n.Format(locale, "runs.history.empty");
            HistoryStateHost.State = FourStateMode.Empty;
        }
        else
        {
            HistoryStateHost.State = FourStateMode.Content;
        }

        PrevPageButton.Content = WorkspaceL10n.Format(locale, "common.back");
        NextPageButton.Content = WorkspaceL10n.Format(locale, "common.next");
        PrevPageButton.IsEnabled = page > 1;
        NextPageButton.IsEnabled = page < totalPages;
        PageInfoText.Text = WorkspaceL10n.Format(
            locale,
            "win.builds.history.pageInfo",
            ("page", page),
            ("total", totalPages),
            ("count", totalCount));
    }

    private void RebuildFilterCombos(GuildLocale locale)
    {
        _suppressSelection = true;

        StateFilterCombo.Items.Clear();
        AddComboOption(StateFilterCombo, string.Empty, WorkspaceL10n.Format(locale, "runs.history.filter.all"));
        AddComboOption(StateFilterCombo, "running", WorkspaceL10n.Format(locale, "win.home.myJobs.state.running"));
        AddComboOption(StateFilterCombo, "queued", WorkspaceL10n.Format(locale, "win.home.myJobs.state.queued"));
        AddComboOption(StateFilterCombo, "succeeded", WorkspaceL10n.Format(locale, "win.home.myJobs.state.succeeded"));
        AddComboOption(StateFilterCombo, "failed", WorkspaceL10n.Format(locale, "runs.history.filter.failed"));
        AddComboOption(StateFilterCombo, "held", WorkspaceL10n.Format(locale, "win.home.myJobs.state.held"));
        AddComboOption(StateFilterCombo, "cancelled", WorkspaceL10n.Format(locale, "win.home.myJobs.state.cancelled"));
        SelectComboByTag(StateFilterCombo, _vm.SelectedState ?? string.Empty);

        RouteFilterCombo.Items.Clear();
        AddComboOption(RouteFilterCombo, string.Empty, WorkspaceL10n.Format(locale, "build.workspace.routeColumn"));
        AddComboOption(RouteFilterCombo, "hub", WorkspaceL10n.Format(locale, "win.builds.history.route.hub"));
        AddComboOption(RouteFilterCombo, "node", WorkspaceL10n.Format(locale, "win.builds.history.route.node"));
        AddComboOption(RouteFilterCombo, "cloud", WorkspaceL10n.Format(locale, "win.builds.history.route.cloud"));
        AddComboOption(RouteFilterCombo, "window", WorkspaceL10n.Format(locale, "win.builds.history.route.window"));
        var routeTag = _vm.SelectedRoute switch
        {
            BuildRouteFilter.Hub => "hub",
            BuildRouteFilter.Node => "node",
            BuildRouteFilter.Cloud => "cloud",
            BuildRouteFilter.Window => "window",
            _ => string.Empty,
        };
        SelectComboByTag(RouteFilterCombo, routeTag);

        KindFilterCombo.Items.Clear();
        AddComboOption(KindFilterCombo, string.Empty, WorkspaceL10n.Format(locale, "runs.history.filter.all"));
        AddComboOption(KindFilterCombo, "turn", WorkspaceL10n.Format(locale, "win.builds.runDetail.kind.turn"));
        AddComboOption(KindFilterCombo, "compile", "Compile");
        AddComboOption(KindFilterCombo, "test", "Test");
        AddComboOption(KindFilterCombo, "package", "Package");
        AddComboOption(KindFilterCombo, "sign", "Sign");
        AddComboOption(KindFilterCombo, "release", "Release");
        AddComboOption(KindFilterCombo, "automation", WorkspaceL10n.Format(locale, "win.builds.runDetail.kind.automation"));
        SelectComboByTag(KindFilterCombo, _vm.SelectedKind ?? string.Empty);

        _suppressSelection = false;
    }

    private static void AddComboOption(ComboBox combo, string tag, string label)
        => combo.Items.Add(new ComboBoxItem { Tag = tag, Content = label });

    private static void SelectComboByTag(ComboBox combo, string tag)
    {
        for (var i = 0; i < combo.Items.Count; i++)
        {
            if (combo.Items[i] is ComboBoxItem { Tag: string t } && string.Equals(t, tag, StringComparison.Ordinal))
            {
                combo.SelectedIndex = i;
                return;
            }
        }

        if (combo.Items.Count > 0) combo.SelectedIndex = 0;
    }

    private async void OnRefreshClicked(object sender, RoutedEventArgs e) => await _vm.LoadAsync();
    private async void OnRetryRequested(object? sender, EventArgs e) => await _vm.LoadAsync();

    private void OnClearFiltersClicked(object sender, RoutedEventArgs e)
    {
        _vm.ClearFilters();
        SearchBox.Text = string.Empty;
        RefreshLocalization();
    }

    private void OnSearchChanged(object sender, TextChangedEventArgs e)
    {
        _vm.SearchQuery = SearchBox.Text;
        RefreshLocalization();
    }

    private void OnStateFilterChanged(object sender, SelectionChangedEventArgs e)
    {
        if (_suppressSelection) return;
        if (StateFilterCombo.SelectedItem is ComboBoxItem { Tag: string tag })
        {
            _vm.SelectedState = string.IsNullOrEmpty(tag) ? null : tag;
            RefreshLocalization();
        }
    }

    private void OnRouteFilterChanged(object sender, SelectionChangedEventArgs e)
    {
        if (_suppressSelection) return;
        if (RouteFilterCombo.SelectedItem is ComboBoxItem { Tag: string tag })
        {
            _vm.SelectedRoute = tag switch
            {
                "hub" => BuildRouteFilter.Hub,
                "node" => BuildRouteFilter.Node,
                "cloud" => BuildRouteFilter.Cloud,
                "window" => BuildRouteFilter.Window,
                _ => null,
            };
            RefreshLocalization();
        }
    }

    private void OnKindFilterChanged(object sender, SelectionChangedEventArgs e)
    {
        if (_suppressSelection) return;
        if (KindFilterCombo.SelectedItem is ComboBoxItem { Tag: string tag })
        {
            _vm.SelectedKind = string.IsNullOrEmpty(tag) ? null : tag;
            RefreshLocalization();
        }
    }

    private async void OnCancelOwnJobClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string jobId } && !string.IsNullOrEmpty(jobId))
        {
            await _vm.CancelOwnJobAsync(jobId);
            RefreshLocalization();
        }
    }

    private void OnOpenRowClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string key } && !string.IsNullOrEmpty(key))
        {
            if (key.StartsWith("job:", StringComparison.Ordinal))
            {
                _session.RouteDeepLink(DeepLinkRoute.Job(key[4..]));
            }
            else if (key.StartsWith("run:", StringComparison.Ordinal))
            {
                _session.RouteDeepLink(DeepLinkRoute.Run(key[4..]));
            }
        }
    }

    private void OnPrevPageClicked(object sender, RoutedEventArgs e)
    {
        _vm.CurrentPage = Math.Max(1, _vm.CurrentPage - 1);
        RefreshLocalization();
    }

    private void OnNextPageClicked(object sender, RoutedEventArgs e)
    {
        _vm.CurrentPage += 1;
        RefreshLocalization();
    }
}
