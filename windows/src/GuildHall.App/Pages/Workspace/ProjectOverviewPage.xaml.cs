// P04 Project overview WinUI 3 page code-behind (WP-152).

using System.Globalization;
using GuildHall.App.Services;
using GuildHall.Core.Net;
using GuildHall.Core.ViewModels.Workspace;
using GuildHall.Design.Controls;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace GuildHall.App.Pages.Workspace;

public sealed record ProjectMemberDisplayRow(string MemberId, string Name, string RolesLabel);

/// <summary>P04 Project overview page.</summary>
public sealed partial class ProjectOverviewPage : UserControl, IWorkspacePage
{
    private readonly AppSession _session;
    private readonly ProjectOverviewViewModel _vm;

    public ProjectOverviewPage(AppSession session, string projectId, IWorkspaceRpcClient? rpcOverride = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        _vm = new ProjectOverviewViewModel(projectId, rpcOverride ?? WorkspaceRpcFactory.Create(session), session.HubStatus);

        InitializeComponent();

        _vm.PropertyChanged += (_, _) => DispatcherQueue.TryEnqueue(RefreshLocalization);
        Loaded += async (_, _) => await OnNavigatedToAsync(null);
        RefreshLocalization();
    }

    public ProjectOverviewViewModel ViewModel => _vm;

    public async Task OnNavigatedToAsync(DeepLinkRoute? route)
    {
        await _vm.LoadAsync();
        DispatcherQueue.TryEnqueue(RefreshLocalization);
    }

    public Task OnNavigatedFromAsync() => Task.CompletedTask;

    public void RefreshLocalization()
    {
        var locale = _session.Locale;
        var ov = _vm.Overview;

        ProjectTitleText.Text = ov is not null && !string.IsNullOrEmpty(ov.Project.Name)
            ? ov.Project.Name
            : WorkspaceL10n.Format(locale, "page.p04.title");
        ProjectMetaText.Text = ov is not null
            ? $"{ov.Project.Id} · {ov.Project.Stage} · {ov.Project.DefaultBackend}"
            : _vm.ProjectId;

        NewThreadButton.Content = WorkspaceL10n.Format(locale, "win.projects.startThread");
        OpenBoardButton.Content = WorkspaceL10n.Format(locale, "project.overview.board");
        RefreshButton.Content = WorkspaceL10n.Format(locale, "common.refresh");

        KpiThreadsLabel.Text = WorkspaceL10n.Format(locale, "win.projectOverview.kpi.threads");
        KpiTurnsLabel.Text = WorkspaceL10n.Format(locale, "win.projectOverview.kpi.turns");
        KpiJobsLabel.Text = WorkspaceL10n.Format(locale, "win.projectOverview.kpi.jobs");
        KpiBacklogLabel.Text = WorkspaceL10n.Format(locale, "win.projectOverview.kpi.backlog");

        KpiThreadsValue.Text = (ov?.OpenThreads ?? 0).ToString(CultureInfo.InvariantCulture);
        KpiTurnsValue.Text = (ov?.RunningTurns ?? 0).ToString(CultureInfo.InvariantCulture);
        KpiJobsValue.Text = (ov?.QueuedJobs ?? 0).ToString(CultureInfo.InvariantCulture);
        KpiBacklogValue.Text = (ov?.OpenBacklogItems ?? 0).ToString(CultureInfo.InvariantCulture);

        BudgetHeadingText.Text = WorkspaceL10n.Format(locale, "win.projectOverview.budgetLabel");
        BudgetValueText.Text = _vm.FormatBudgetSummary(locale);

        RecentThreadsHeading.Text = WorkspaceL10n.Format(locale, "win.projectOverview.recentThreads");
        MembersHeading.Text = WorkspaceL10n.Format(locale, "win.projectOverview.members");

        var openLabel = WorkspaceL10n.Format(locale, "common.open");
        ProjectThreadsRepeater.ItemsSource = _vm.Threads
            .Select(t => new HomeThreadDisplayRow(t.Id, string.IsNullOrEmpty(t.Title) ? t.Id : t.Title, t.Status, openLabel))
            .ToArray();

        MembersRepeater.ItemsSource = (ov?.Members ?? [])
            .Select(m => new ProjectMemberDisplayRow(
                m.MemberId,
                string.IsNullOrEmpty(m.Name) ? m.MemberId : m.Name,
                string.Join(", ", m.Roles)))
            .ToArray();

        OverviewStateHost.Locale = locale;
        if (_vm.IsLoading && ov is null)
        {
            OverviewStateHost.State = FourStateMode.Loading;
        }
        else if (!string.IsNullOrEmpty(_vm.ErrorMessage) && ov is null)
        {
            OverviewStateHost.ErrorMessage = _vm.ErrorMessage;
            OverviewStateHost.State = FourStateMode.Error;
        }
        else
        {
            OverviewStateHost.State = FourStateMode.Content;
        }
    }

    private async void OnRefreshClicked(object sender, RoutedEventArgs e) => await _vm.LoadAsync();
    private async void OnRetryRequested(object? sender, EventArgs e) => await _vm.LoadAsync();

    private void OnNewThreadClicked(object sender, RoutedEventArgs e)
        => _session.RouteDeepLink(DeepLinkRoute.Thread("new"));

    private void OnOpenBoardClicked(object sender, RoutedEventArgs e)
        => _session.RouteDeepLink(DeepLinkRoute.ProjectBoard(_vm.ProjectId));

    private void OnOpenThreadClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string threadId })
        {
            _session.RouteDeepLink(DeepLinkRoute.Thread(threadId));
        }
    }
}
