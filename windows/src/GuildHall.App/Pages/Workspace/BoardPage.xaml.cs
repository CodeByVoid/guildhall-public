// P22 Project Board WinUI 3 page code-behind (WP-155):
// Kanban drag-and-drop and accessible column moves with optimistic expected_version,
// amber "Changed in Feishu, review" badge, and unified side-by-side conflict banner.

using GuildHall.App.Services;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.L10n;
using GuildHall.Core.Net;
using GuildHall.Core.ViewModels.Workspace;
using GuildHall.Design.Controls;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;
using Windows.ApplicationModel.DataTransfer;

namespace GuildHall.App.Pages.Workspace;

public sealed record BoardCardDisplayRow(
    string ItemId,
    string Heading,
    string MetaLine,
    string SyncBadgeText,
    Visibility SyncWarningVisibility,
    string OpenLabel,
    string MoveLeftPayload,
    string MoveLeftLabel,
    Visibility MoveLeftVisibility,
    string MoveRightPayload,
    string MoveRightLabel,
    Visibility MoveRightVisibility,
    string MarkReviewedLabel,
    Visibility MarkReviewedVisibility,
    string ResolveConflictLabel,
    Visibility ResolveConflictVisibility);

public sealed record BoardConflictFieldDisplayRow(
    string Field,
    string LocalHeading,
    string LocalValue,
    string RemoteHeading,
    string RemoteValue,
    string KeepMineLabel,
    string UseRemoteLabel);

/// <summary>P22 Project Board workspace page (WP-155).</summary>
public sealed partial class BoardPage : UserControl, IWorkspacePage
{
    private readonly AppSession _session;
    private readonly BoardViewModel _vm;
    private bool _suppressSelection;

    public BoardPage(AppSession session, string projectId, IWorkspaceRpcClient? rpcOverride = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        _vm = new BoardViewModel(projectId, rpcOverride ?? WorkspaceRpcFactory.Create(session));

        InitializeComponent();

        _vm.PropertyChanged += (_, _) => DispatcherQueue.TryEnqueue(RefreshLocalization);
        Loaded += async (_, _) => await OnNavigatedToAsync(null);
        RefreshLocalization();
    }

    public BoardViewModel ViewModel => _vm;

    public async Task OnNavigatedToAsync(DeepLinkRoute? route)
    {
        await _vm.LoadAsync();
        DispatcherQueue.TryEnqueue(RefreshLocalization);
    }

    public Task OnNavigatedFromAsync() => Task.CompletedTask;

    public void RefreshLocalization()
    {
        var locale = _session.Locale;

        TitleText.Text = WorkspaceL10n.Format(locale, "page.p22.title");
        RefreshButton.Content = WorkspaceL10n.Format(locale, "common.refresh");
        SearchBox.PlaceholderText = WorkspaceL10n.Format(locale, "common.search");
        FilterAllButton.Content = WorkspaceL10n.Format(locale, "win.board.filter.all");
        FilterFeishuButton.Content = WorkspaceL10n.Format(locale, "win.board.filter.feishuChanged");
        FilterConflictsButton.Content = WorkspaceL10n.Format(locale, "win.board.filter.conflicts");
        NewCardTitleBox.PlaceholderText = WorkspaceL10n.Format(locale, "win.board.newCardPlaceholder");
        AddCardButton.Content = WorkspaceL10n.Format(locale, "win.board.addCard");

        FeishuChangedChip.Visibility = _vm.FeishuChangedCount > 0 ? Visibility.Visible : Visibility.Collapsed;
        FeishuChangedChip.Label = $"{WorkspaceL10n.Format(locale, "win.board.sync.feishuChanged")} ({_vm.FeishuChangedCount})";

        ConflictsChip.Visibility = _vm.ConflictCount > 0 ? Visibility.Visible : Visibility.Collapsed;
        ConflictsChip.Label = $"{WorkspaceL10n.Format(locale, "win.board.sync.conflict")} ({_vm.ConflictCount})";

        RebuildColumnCombo(locale);

        // Active Conflict Resolution Banner
        if (_vm.ActiveConflict is { } conflict)
        {
            ConflictBannerBorder.Visibility = Visibility.Visible;
            ConflictBannerHeadingText.Text = WorkspaceL10n.Format(locale, "win.board.conflict.bannerTitle");
            ConflictBannerSubText.Text = $"{conflict.ItemKey} · {conflict.ItemTitle} (v{conflict.LocalVersion} vs v{conflict.ServerVersion})";
            DismissConflictButton.Content = WorkspaceL10n.Format(locale, "common.close");
            var localHeading = WorkspaceL10n.Format(locale, "win.board.conflict.localHeading");
            var remoteHeading = WorkspaceL10n.Format(locale, "win.board.conflict.remoteHeading");
            var keepMine = WorkspaceL10n.Format(locale, "win.board.conflict.keepMine");
            var useRemote = WorkspaceL10n.Format(locale, "win.board.conflict.useRemote");
            ConflictFieldsRepeater.ItemsSource = conflict.Fields
                .Where(static f => !f.IsResolved)
                .Select(f => new BoardConflictFieldDisplayRow(f.Field, localHeading, f.LocalValue, remoteHeading, f.RemoteValue, keepMine, useRemote))
                .ToArray();
        }
        else
        {
            ConflictBannerBorder.Visibility = Visibility.Collapsed;
        }

        if (!string.IsNullOrEmpty(_vm.ErrorMessage))
        {
            ErrorBannerText.Text = _vm.ErrorMessage;
            ErrorBannerBorder.Visibility = Visibility.Visible;
        }
        else
        {
            ErrorBannerBorder.Visibility = Visibility.Collapsed;
        }

        // Columns & Cards
        var todoItems = _vm.GetItemsInColumn("todo");
        var inProgItems = _vm.GetItemsInColumn("in_progress");
        var reviewItems = _vm.GetItemsInColumn("review");
        var doneItems = _vm.GetItemsInColumn("done");

        TodoColumnHeader.Text = $"{BacklogFieldsHelper.ColumnLabel("todo", locale)} ({todoItems.Count})";
        InProgressColumnHeader.Text = $"{BacklogFieldsHelper.ColumnLabel("in_progress", locale)} ({inProgItems.Count})";
        ReviewColumnHeader.Text = $"{BacklogFieldsHelper.ColumnLabel("review", locale)} ({reviewItems.Count})";
        DoneColumnHeader.Text = $"{BacklogFieldsHelper.ColumnLabel("done", locale)} ({doneItems.Count})";

        TodoRepeater.ItemsSource = BuildCardRows(todoItems, 0, locale);
        InProgressRepeater.ItemsSource = BuildCardRows(inProgItems, 1, locale);
        ReviewRepeater.ItemsSource = BuildCardRows(reviewItems, 2, locale);
        DoneRepeater.ItemsSource = BuildCardRows(doneItems, 3, locale);

        BoardStateHost.Locale = locale;
        if (_vm.IsLoading && _vm.Items.IsEmpty)
        {
            BoardStateHost.State = FourStateMode.Loading;
        }
        else if (!string.IsNullOrEmpty(_vm.ErrorMessage) && _vm.Items.IsEmpty)
        {
            BoardStateHost.ErrorMessage = _vm.ErrorMessage;
            BoardStateHost.State = FourStateMode.Error;
        }
        else
        {
            BoardStateHost.State = FourStateMode.Content;
        }
    }

    private BoardCardDisplayRow[] BuildCardRows(IReadOnlyList<Core.Stores.BacklogItemRecord> items, int columnIndex, GuildLocale locale)
    {
        var cols = BacklogFieldsHelper.DefaultColumns;
        var openLabel = WorkspaceL10n.Format(locale, "common.open");
        var leftLabel = WorkspaceL10n.Format(locale, "win.board.moveLeft");
        var rightLabel = WorkspaceL10n.Format(locale, "win.board.moveRight");
        var reviewLabel = WorkspaceL10n.Format(locale, "win.board.feishuReview.markReviewed");
        var resolveLabel = WorkspaceL10n.Format(locale, "win.board.sync.conflict");

        return items.Select(item =>
        {
            var parsed = BacklogFieldsHelper.Parse(item);
            var badge = BacklogFieldsHelper.GetSyncBadge(item, locale);
            var heading = string.IsNullOrEmpty(item.Key) ? item.Title : $"{item.Key} · {item.Title}";
            var meta = string.IsNullOrEmpty(parsed.Assignee)
                ? $"{parsed.Priority} · v{item.Version}"
                : $"{parsed.Priority} · {parsed.Assignee} · v{item.Version}";
            var leftPayload = columnIndex > 0 ? $"{item.Id}|{cols[columnIndex - 1]}" : string.Empty;
            var rightPayload = columnIndex < cols.Length - 1 ? $"{item.Id}|{cols[columnIndex + 1]}" : string.Empty;

            return new BoardCardDisplayRow(
                ItemId: item.Id,
                Heading: heading,
                MetaLine: meta,
                SyncBadgeText: badge.Label,
                SyncWarningVisibility: badge.Kind is BacklogSyncBadgeKind.ChangedInFeishu or BacklogSyncBadgeKind.Conflict
                    ? Visibility.Visible
                    : Visibility.Collapsed,
                OpenLabel: openLabel,
                MoveLeftPayload: leftPayload,
                MoveLeftLabel: leftLabel,
                MoveLeftVisibility: columnIndex > 0 ? Visibility.Visible : Visibility.Collapsed,
                MoveRightPayload: rightPayload,
                MoveRightLabel: rightLabel,
                MoveRightVisibility: columnIndex < cols.Length - 1 ? Visibility.Visible : Visibility.Collapsed,
                MarkReviewedLabel: reviewLabel,
                MarkReviewedVisibility: badge.Kind == BacklogSyncBadgeKind.ChangedInFeishu ? Visibility.Visible : Visibility.Collapsed,
                ResolveConflictLabel: resolveLabel,
                ResolveConflictVisibility: badge.Kind == BacklogSyncBadgeKind.Conflict ? Visibility.Visible : Visibility.Collapsed);
        }).ToArray();
    }

    private void RebuildColumnCombo(GuildLocale locale)
    {
        _suppressSelection = true;
        NewCardColumnCombo.Items.Clear();
        var selectedIdx = 0;
        var cols = BacklogFieldsHelper.DefaultColumns;
        for (var i = 0; i < cols.Length; i++)
        {
            NewCardColumnCombo.Items.Add(new ComboBoxItem { Tag = cols[i], Content = BacklogFieldsHelper.ColumnLabel(cols[i], locale) });
            if (string.Equals(cols[i], _vm.NewCardColumn, StringComparison.Ordinal))
            {
                selectedIdx = i;
            }
        }

        NewCardColumnCombo.SelectedIndex = selectedIdx;
        _suppressSelection = false;
    }

    private async void OnRefreshClicked(object sender, RoutedEventArgs e) => await _vm.LoadAsync();
    private async void OnRetryRequested(object? sender, EventArgs e) => await _vm.LoadAsync();

    private void OnSearchChanged(object sender, TextChangedEventArgs e)
    {
        _vm.SearchQuery = SearchBox.Text;
        RefreshLocalization();
    }

    private void OnFilterAllClicked(object sender, RoutedEventArgs e) { _vm.FilterMode = BoardFilterMode.All; RefreshLocalization(); }
    private void OnFilterFeishuClicked(object sender, RoutedEventArgs e) { _vm.FilterMode = BoardFilterMode.FeishuChanged; RefreshLocalization(); }
    private void OnFilterConflictsClicked(object sender, RoutedEventArgs e) { _vm.FilterMode = BoardFilterMode.Conflicts; RefreshLocalization(); }

    private void OnNewCardColumnChanged(object sender, SelectionChangedEventArgs e)
    {
        if (_suppressSelection) return;
        if (NewCardColumnCombo.SelectedItem is ComboBoxItem { Tag: string col })
        {
            _vm.NewCardColumn = col;
        }
    }

    private async void OnAddCardClicked(object sender, RoutedEventArgs e)
    {
        _vm.NewCardTitle = NewCardTitleBox.Text;
        var created = await _vm.CreateCardAsync();
        if (created is not null)
        {
            NewCardTitleBox.Text = string.Empty;
        }
    }

    private void OnOpenCardClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string itemId } && !string.IsNullOrEmpty(itemId))
        {
            _session.RouteDeepLink(DeepLinkRoute.BacklogItem(itemId));
        }
    }

    private async void OnMoveCardColumnClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string payload } && !string.IsNullOrEmpty(payload))
        {
            var parts = payload.Split('|', 2);
            if (parts.Length == 2)
            {
                await _vm.MoveCardAsync(parts[0], parts[1]);
                RefreshLocalization();
            }
        }
    }

    private void OnCardDragStarting(UIElement sender, DragStartingEventArgs args)
    {
        if (sender is FrameworkElement { Tag: string itemId } && !string.IsNullOrEmpty(itemId))
        {
            args.Data.SetText(itemId);
            args.Data.RequestedOperation = DataPackageOperation.Move;
        }
    }

    private void OnColumnDragOver(object sender, DragEventArgs e)
    {
        e.AcceptedOperation = DataPackageOperation.Move;
    }

    private async void OnColumnDrop(object sender, DragEventArgs e)
    {
        if (sender is FrameworkElement { Tag: string targetColumn }
            && e.DataView.Contains(StandardDataFormats.Text))
        {
            var itemId = await e.DataView.GetTextAsync();
            if (!string.IsNullOrWhiteSpace(itemId))
            {
                await _vm.MoveCardAsync(itemId.Trim(), targetColumn);
                RefreshLocalization();
            }
        }
    }

    private async void OnMarkFeishuReviewedClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string itemId } && !string.IsNullOrEmpty(itemId))
        {
            await _vm.MarkFeishuChangeReviewedAsync(itemId);
        }
    }

    private void OnOpenFeishuConflictClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string itemId } && !string.IsNullOrEmpty(itemId))
        {
            var item = _vm.Items.FirstOrDefault(i => i.Id == itemId);
            if (item is not null)
            {
                _vm.OpenFeishuConflict(item);
                RefreshLocalization();
            }
        }
    }

    private async void OnConflictKeepMineClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string field } && !string.IsNullOrEmpty(field))
        {
            await _vm.ResolveConflictFieldAsync(field, SyncChoice.Local);
        }
    }

    private async void OnConflictUseRemoteClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string field } && !string.IsNullOrEmpty(field))
        {
            await _vm.ResolveConflictFieldAsync(field, SyncChoice.Remote);
        }
    }

    private void OnDismissConflictClicked(object sender, RoutedEventArgs e)
    {
        _vm.DismissConflict();
        RefreshLocalization();
    }
}
