// P16 Search & Command Palette WinUI 3 page code-behind (WP-155).
// Enforces D2 private-thread isolation and Up/Down/Enter keyboard selection.

using GuildHall.App.Services;
using GuildHall.Core.L10n;
using GuildHall.Core.Net;
using GuildHall.Core.ViewModels.Workspace;
using GuildHall.Design.Controls;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;
using Microsoft.UI.Xaml.Input;
using Windows.System;

namespace GuildHall.App.Pages.Workspace;

public sealed record SearchResultDisplayRow(
    string RowId,
    string Title,
    string Subtitle,
    string Snippet,
    Visibility SnippetVisibility,
    string PrivateBadgeText,
    Visibility PrivateBadgeVisibility,
    string OpenLabel);

/// <summary>P16 Search &amp; Command Palette workspace page (WP-155).</summary>
public sealed partial class SearchPage : UserControl, IWorkspacePage
{
    private readonly AppSession _session;
    private readonly SearchViewModel _vm;
    private IReadOnlyList<SearchResultRow> _currentRows = Array.Empty<SearchResultRow>();
    private bool _suppressSelection;

    public SearchPage(AppSession session, IWorkspaceRpcClient? rpcOverride = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        _vm = new SearchViewModel(rpcOverride ?? WorkspaceRpcFactory.Create(session));
        _vm.CurrentMember = session.CurrentMember;

        InitializeComponent();

        _vm.PropertyChanged += (_, _) => DispatcherQueue.TryEnqueue(RefreshLocalization);
        Loaded += async (_, _) => await OnNavigatedToAsync(null);
        RefreshLocalization();
    }

    public SearchViewModel ViewModel => _vm;

    public async Task OnNavigatedToAsync(DeepLinkRoute? route)
    {
        _vm.CurrentMember = _session.CurrentMember;
        await _vm.ExecuteSearchAsync();
        DispatcherQueue.TryEnqueue(RefreshLocalization);
    }

    public Task OnNavigatedFromAsync() => Task.CompletedTask;

    public void RefreshLocalization()
    {
        var locale = _session.Locale;

        TitleText.Text = WorkspaceL10n.Format(locale, "page.p16.title");
        ShortcutHintText.Text = WorkspaceL10n.Format(locale, "search.shortcutHint");
        SearchQueryBox.PlaceholderText = WorkspaceL10n.Format(locale, "search.placeholder");
        SearchButton.Content = WorkspaceL10n.Format(locale, "common.search");

        RebuildFilterCombos(locale);

        _currentRows = _vm.GetResults(locale);
        var openLabel = WorkspaceL10n.Format(locale, "common.open");
        var privateBadge = WorkspaceL10n.Format(locale, "win.thread.privateBadge");

        var display = _currentRows.Select((r, idx) =>
        {
            var title = idx == _vm.SelectedIndex ? $"▶ {r.Title}" : r.Title;
            return new SearchResultDisplayRow(
                RowId: r.Id,
                Title: title,
                Subtitle: string.IsNullOrEmpty(r.ProjectId) ? r.Subtitle : $"{r.Subtitle} · {r.ProjectId}",
                Snippet: r.Snippet,
                SnippetVisibility: !string.IsNullOrWhiteSpace(r.Snippet) ? Visibility.Visible : Visibility.Collapsed,
                PrivateBadgeText: privateBadge,
                PrivateBadgeVisibility: r.IsPrivate ? Visibility.Visible : Visibility.Collapsed,
                OpenLabel: openLabel);
        }).ToArray();

        ResultsRepeater.ItemsSource = display;
        SearchStateHost.Locale = locale;
        if (_vm.IsSearching && display.Length == 0)
        {
            SearchStateHost.State = FourStateMode.Loading;
        }
        else if (!string.IsNullOrEmpty(_vm.ErrorMessage) && display.Length == 0)
        {
            SearchStateHost.ErrorMessage = _vm.ErrorMessage;
            SearchStateHost.State = FourStateMode.Error;
        }
        else if (display.Length == 0)
        {
            SearchStateHost.EmptyTitle = WorkspaceL10n.Format(locale, "page.p16.title");
            SearchStateHost.EmptyMessage = WorkspaceL10n.Format(locale, "search.empty");
            SearchStateHost.State = FourStateMode.Empty;
        }
        else
        {
            SearchStateHost.State = FourStateMode.Content;
        }
    }

    private void RebuildFilterCombos(GuildLocale locale)
    {
        _suppressSelection = true;

        KindFilterCombo.Items.Clear();
        AddOption(KindFilterCombo, SearchKindFilter.All, WorkspaceL10n.Format(locale, "win.search.kind.all"));
        AddOption(KindFilterCombo, SearchKindFilter.Threads, WorkspaceL10n.Format(locale, "win.search.kind.threads"));
        AddOption(KindFilterCombo, SearchKindFilter.Messages, WorkspaceL10n.Format(locale, "win.search.kind.messages"));
        AddOption(KindFilterCombo, SearchKindFilter.Projects, WorkspaceL10n.Format(locale, "win.search.kind.projects"));
        AddOption(KindFilterCombo, SearchKindFilter.BacklogItems, WorkspaceL10n.Format(locale, "win.search.kind.backlog"));
        AddOption(KindFilterCombo, SearchKindFilter.Commands, WorkspaceL10n.Format(locale, "win.search.kind.commands"));
        KindFilterCombo.SelectedIndex = (int)_vm.KindFilter;

        VisibilityFilterCombo.Items.Clear();
        AddOption(VisibilityFilterCombo, SearchVisibilityFilter.All, WorkspaceL10n.Format(locale, "win.search.visibility.all"));
        AddOption(VisibilityFilterCombo, SearchVisibilityFilter.SharedOnly, WorkspaceL10n.Format(locale, "win.search.visibility.shared"));
        AddOption(VisibilityFilterCombo, SearchVisibilityFilter.MyPrivateOnly, WorkspaceL10n.Format(locale, "win.search.visibility.myPrivate"));
        VisibilityFilterCombo.SelectedIndex = (int)_vm.VisibilityFilter;

        _suppressSelection = false;
    }

    private static void AddOption(ComboBox combo, object tag, string label)
        => combo.Items.Add(new ComboBoxItem { Tag = tag, Content = label });

    private void OnQueryTextChanged(object sender, TextChangedEventArgs e)
    {
        _vm.Query = SearchQueryBox.Text;
        RefreshLocalization();
    }

    private async void OnSearchClicked(object sender, RoutedEventArgs e)
    {
        _vm.Query = SearchQueryBox.Text;
        await _vm.ExecuteSearchAsync();
    }

    private async void OnRetryRequested(object? sender, EventArgs e) => await _vm.ExecuteSearchAsync();

    private void OnQueryKeyDown(object sender, KeyRoutedEventArgs e)
    {
        if (e.Key == VirtualKey.Down)
        {
            e.Handled = true;
            _vm.MoveSelectionDown(_currentRows.Count);
            RefreshLocalization();
        }
        else if (e.Key == VirtualKey.Up)
        {
            e.Handled = true;
            _vm.MoveSelectionUp();
            RefreshLocalization();
        }
        else if (e.Key == VirtualKey.Enter)
        {
            e.Handled = true;
            if (_currentRows.Count > 0)
            {
                var idx = Math.Clamp(_vm.SelectedIndex, 0, _currentRows.Count - 1);
                _session.RouteDeepLink(_currentRows[idx].Route);
            }
        }
    }

    private void OnKindFilterChanged(object sender, SelectionChangedEventArgs e)
    {
        if (_suppressSelection) return;
        if (KindFilterCombo.SelectedItem is ComboBoxItem { Tag: SearchKindFilter kind })
        {
            _vm.KindFilter = kind;
            RefreshLocalization();
        }
    }

    private void OnVisibilityFilterChanged(object sender, SelectionChangedEventArgs e)
    {
        if (_suppressSelection) return;
        if (VisibilityFilterCombo.SelectedItem is ComboBoxItem { Tag: SearchVisibilityFilter vis })
        {
            _vm.VisibilityFilter = vis;
            RefreshLocalization();
        }
    }

    private void OnOpenResultClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string rowId } && !string.IsNullOrEmpty(rowId))
        {
            var match = _currentRows.FirstOrDefault(r => r.Id == rowId);
            if (match is not null)
            {
                _session.RouteDeepLink(match.Route);
            }
        }
    }
}
