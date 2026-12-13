// P03 Projects WinUI 3 page code-behind (WP-152).

using GuildHall.App.Services;
using GuildHall.Core.Net;
using GuildHall.Core.ViewModels.Workspace;
using GuildHall.Design.Controls;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace GuildHall.App.Pages.Workspace;

public sealed record ProjectDisplayRow(
    string ProjectId,
    string Name,
    string MetaLine,
    string OverviewLabel,
    string BoardLabel);

/// <summary>P03 Projects list and creation page.</summary>
public sealed partial class ProjectsPage : UserControl, IWorkspacePage
{
    private readonly AppSession _session;
    private readonly ProjectsViewModel _vm;

    public ProjectsPage(AppSession session, IWorkspaceRpcClient? rpcOverride = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        _vm = new ProjectsViewModel(rpcOverride ?? WorkspaceRpcFactory.Create(session));

        InitializeComponent();

        _vm.PropertyChanged += (_, _) => DispatcherQueue.TryEnqueue(RefreshLocalization);
        Loaded += async (_, _) => await OnNavigatedToAsync(null);
        RefreshLocalization();
    }

    public ProjectsViewModel ViewModel => _vm;

    public async Task OnNavigatedToAsync(DeepLinkRoute? route)
    {
        await _vm.LoadAsync();
        DispatcherQueue.TryEnqueue(RefreshLocalization);
    }

    public Task OnNavigatedFromAsync() => Task.CompletedTask;

    public void RefreshLocalization()
    {
        var locale = _session.Locale;
        TitleText.Text = WorkspaceL10n.Format(locale, "page.p03.title");
        RefreshButton.Content = WorkspaceL10n.Format(locale, "common.refresh");
        SearchBox.PlaceholderText = WorkspaceL10n.Format(locale, "win.projects.searchPlaceholder");
        IncludeArchivedCheckBox.Content = WorkspaceL10n.Format(locale, "win.projects.includeArchived");

        CreateHeadingText.Text = WorkspaceL10n.Format(locale, "win.projects.create.title");
        NewNameBox.PlaceholderText = WorkspaceL10n.Format(locale, "win.projects.create.name");
        NewBackendBox.PlaceholderText = WorkspaceL10n.Format(locale, "win.projects.create.backend");
        NewRepoUrlBox.PlaceholderText = WorkspaceL10n.Format(locale, "win.projects.create.repoUrl");
        CreateButton.Content = WorkspaceL10n.Format(locale, "projects.new");

        if (!string.IsNullOrEmpty(_vm.ValidationError))
        {
            ValidationErrorText.Text = _vm.ValidationError;
            ValidationErrorText.Visibility = Visibility.Visible;
        }
        else
        {
            ValidationErrorText.Visibility = Visibility.Collapsed;
        }

        var overviewLabel = WorkspaceL10n.Format(locale, "win.projects.openOverview");
        var boardLabel = WorkspaceL10n.Format(locale, "win.projects.openBoard");
        var rows = _vm.FilteredProjects.Select(p => new ProjectDisplayRow(
            p.Id,
            p.Name,
            $"{p.Id} · {p.Stage} · {p.DefaultBackend}",
            overviewLabel,
            boardLabel)).ToArray();

        ProjectsRepeater.ItemsSource = rows;
        ProjectsStateHost.Locale = locale;
        if (_vm.IsLoading && rows.Length == 0)
        {
            ProjectsStateHost.State = FourStateMode.Loading;
        }
        else if (!string.IsNullOrEmpty(_vm.ErrorMessage) && rows.Length == 0)
        {
            ProjectsStateHost.ErrorMessage = _vm.ErrorMessage;
            ProjectsStateHost.State = FourStateMode.Error;
        }
        else if (rows.Length == 0)
        {
            ProjectsStateHost.EmptyTitle = WorkspaceL10n.Format(locale, "page.p03.title");
            ProjectsStateHost.EmptyMessage = WorkspaceL10n.Format(locale, "projects.empty");
            ProjectsStateHost.State = FourStateMode.Empty;
        }
        else
        {
            ProjectsStateHost.State = FourStateMode.Content;
        }
    }

    private async void OnRefreshClicked(object sender, RoutedEventArgs e) => await _vm.LoadAsync();
    private async void OnRetryRequested(object? sender, EventArgs e) => await _vm.LoadAsync();

    private void OnSearchTextChanged(object sender, TextChangedEventArgs e)
    {
        _vm.SearchQuery = SearchBox.Text;
        RefreshLocalization();
    }

    private void OnIncludeArchivedChanged(object sender, RoutedEventArgs e)
    {
        _vm.IncludeArchived = IncludeArchivedCheckBox.IsChecked == true;
        RefreshLocalization();
    }

    private async void OnCreateProjectClicked(object sender, RoutedEventArgs e)
    {
        _vm.NewProjectName = NewNameBox.Text;
        _vm.NewProjectBackend = NewBackendBox.Text;
        _vm.NewProjectRepoUrl = NewRepoUrlBox.Text;
        var created = await _vm.CreateProjectAsync(_session.Locale);
        if (created is not null)
        {
            NewNameBox.Text = string.Empty;
            NewRepoUrlBox.Text = string.Empty;
        }

        RefreshLocalization();
    }

    private void OnOpenOverviewClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string projectId })
        {
            _session.RouteDeepLink(DeepLinkRoute.Project(projectId));
        }
    }

    private void OnOpenBoardClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string projectId })
        {
            _session.RouteDeepLink(DeepLinkRoute.ProjectBoard(projectId));
        }
    }
}
