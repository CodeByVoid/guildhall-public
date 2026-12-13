// P29 Backlog Item detail & structured Base editor WinUI 3 page code-behind (WP-155).

using GuildHall.App.Services;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.L10n;
using GuildHall.Core.Net;
using GuildHall.Core.Stores;
using GuildHall.Core.ViewModels.Workspace;
using GuildHall.Design.Controls;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace GuildHall.App.Pages.Workspace;

public sealed record BacklogCustomFieldDisplayRow(string Key, string Value, string RemoveLabel);

public sealed record BacklogLinkedThreadDisplayRow(string ThreadId, string OpenLabel);

public sealed record BacklogHistoryDisplayRow(string Entry);

/// <summary>P29 Backlog item detail workspace page (WP-155).</summary>
public sealed partial class BacklogItemPage : UserControl, IWorkspacePage
{
    private static readonly string[] PriorityOptions = ["P0", "P1", "P2", "P3"];

    private readonly AppSession _session;
    private readonly BacklogItemViewModel _vm;
    private bool _suppressInput;

    public BacklogItemPage(AppSession session, string itemId, IWorkspaceRpcClient? rpcOverride = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        _vm = new BacklogItemViewModel(itemId, rpcOverride ?? WorkspaceRpcFactory.Create(session));

        InitializeComponent();

        _vm.PropertyChanged += (_, _) => DispatcherQueue.TryEnqueue(RefreshLocalization);
        Loaded += async (_, _) => await OnNavigatedToAsync(null);
        RefreshLocalization();
    }

    public BacklogItemViewModel ViewModel => _vm;

    public async Task OnNavigatedToAsync(DeepLinkRoute? route)
    {
        await _vm.LoadAsync();
        DispatcherQueue.TryEnqueue(RefreshLocalization);
    }

    public Task OnNavigatedFromAsync() => Task.CompletedTask;

    public void RefreshLocalization()
    {
        var locale = _session.Locale;
        var item = _vm.Item;

        HeaderTitleText.Text = item is not null
            ? (string.IsNullOrEmpty(item.Key) ? item.Title : $"{item.Key} · {item.Title}")
            : WorkspaceL10n.Format(locale, "page.p29.title");

        if (_vm.GetSyncBadge(locale) is { } badge)
        {
            SyncBadgeChip.Label = badge.Label;
            SyncBadgeChip.Tone = badge.Tone;
            SyncBadgeChip.Visibility = Visibility.Visible;
        }
        else
        {
            SyncBadgeChip.Visibility = Visibility.Collapsed;
        }

        BackToBoardButton.Content = WorkspaceL10n.Format(locale, "page.p22.title");
        StartThreadButton.Content = WorkspaceL10n.Format(locale, "backlog.createThread");
        SaveButton.Content = WorkspaceL10n.Format(locale, "common.save");
        SaveButton.IsEnabled = !_vm.IsSaving;

        if (_vm.SavedVersionBanner is long savedVer)
        {
            SavedBannerText.Text = WorkspaceL10n.Format(locale, "win.backlog.savedVersion", ("version", savedVer));
            SavedBannerBorder.Visibility = Visibility.Visible;
        }
        else
        {
            SavedBannerBorder.Visibility = Visibility.Collapsed;
        }

        if (_vm.HasFeishuRemoteChange)
        {
            FeishuChangedBannerText.Text = WorkspaceL10n.Format(locale, "win.board.sync.feishuChanged");
            FeishuChangedBannerBorder.Visibility = Visibility.Visible;
        }
        else
        {
            FeishuChangedBannerBorder.Visibility = Visibility.Collapsed;
        }

        if (_vm.ActiveConflict is { } conflict)
        {
            ConflictBannerBorder.Visibility = Visibility.Visible;
            ConflictHeadingText.Text = WorkspaceL10n.Format(locale, "win.board.conflict.bannerTitle");
            var localH = WorkspaceL10n.Format(locale, "win.board.conflict.localHeading");
            var remoteH = WorkspaceL10n.Format(locale, "win.board.conflict.remoteHeading");
            var keepMine = WorkspaceL10n.Format(locale, "win.board.conflict.keepMine");
            var useRemote = WorkspaceL10n.Format(locale, "win.board.conflict.useRemote");
            ConflictFieldsRepeater.ItemsSource = conflict.Fields
                .Select(f => new BoardConflictFieldDisplayRow(f.Field, localH, f.LocalValue, remoteH, f.RemoteValue, keepMine, useRemote))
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

        TitleFieldLabel.Text = WorkspaceL10n.Format(locale, "win.backlog.field.title");
        ColumnFieldLabel.Text = WorkspaceL10n.Format(locale, "win.backlog.field.column");
        PriorityFieldLabel.Text = WorkspaceL10n.Format(locale, "win.backlog.field.priority");
        AssigneeFieldLabel.Text = WorkspaceL10n.Format(locale, "win.backlog.field.assignee");
        DescriptionFieldLabel.Text = WorkspaceL10n.Format(locale, "win.backlog.field.description");
        CustomFieldsHeadingText.Text = WorkspaceL10n.Format(locale, "win.backlog.field.customHeading");
        AddCustomFieldButton.Content = WorkspaceL10n.Format(locale, "win.backlog.field.addCustom");
        LinkedThreadsHeadingText.Text = WorkspaceL10n.Format(locale, "win.backlog.linkedThreads");
        HistoryHeadingText.Text = WorkspaceL10n.Format(locale, "win.backlog.history");

        _suppressInput = true;
        if (TitleBox.Text != _vm.TitleDraft) TitleBox.Text = _vm.TitleDraft;
        if (AssigneeBox.Text != _vm.AssigneeDraft) AssigneeBox.Text = _vm.AssigneeDraft;
        if (DescriptionBox.Text != _vm.DescriptionDraft) DescriptionBox.Text = _vm.DescriptionDraft;
        RebuildCombos(locale);
        _suppressInput = false;

        var removeLabel = WorkspaceL10n.Format(locale, "common.delete");
        CustomFieldsRepeater.ItemsSource = _vm.CustomFields
            .Select(cf => new BacklogCustomFieldDisplayRow(cf.Key, cf.Value, removeLabel))
            .ToArray();

        var openLabel = WorkspaceL10n.Format(locale, "common.open");
        LinkedThreadsRepeater.ItemsSource = _vm.LinkedThreadIds
            .Select(tid => new BacklogLinkedThreadDisplayRow(tid, openLabel))
            .ToArray();

        HistoryRepeater.ItemsSource = _vm.HistoryLines
            .Select(static line => new BacklogHistoryDisplayRow(line))
            .ToArray();

        ItemStateHost.Locale = locale;
        if (_vm.IsLoading && item is null)
        {
            ItemStateHost.State = FourStateMode.Loading;
        }
        else if (!string.IsNullOrEmpty(_vm.ErrorMessage) && item is null)
        {
            ItemStateHost.ErrorMessage = _vm.ErrorMessage;
            ItemStateHost.State = FourStateMode.Error;
        }
        else
        {
            ItemStateHost.State = FourStateMode.Content;
        }
    }

    private void RebuildCombos(GuildLocale locale)
    {
        ColumnCombo.Items.Clear();
        var colIdx = 0;
        var cols = BacklogFieldsHelper.DefaultColumns;
        for (var i = 0; i < cols.Length; i++)
        {
            ColumnCombo.Items.Add(new ComboBoxItem { Tag = cols[i], Content = BacklogFieldsHelper.ColumnLabel(cols[i], locale) });
            if (string.Equals(cols[i], _vm.ColumnDraft, StringComparison.Ordinal)) colIdx = i;
        }

        ColumnCombo.SelectedIndex = colIdx;

        PriorityCombo.Items.Clear();
        var prioIdx = 2;
        for (var i = 0; i < PriorityOptions.Length; i++)
        {
            PriorityCombo.Items.Add(new ComboBoxItem { Tag = PriorityOptions[i], Content = PriorityOptions[i] });
            if (string.Equals(PriorityOptions[i], _vm.PriorityDraft, StringComparison.OrdinalIgnoreCase)) prioIdx = i;
        }

        PriorityCombo.SelectedIndex = prioIdx;
    }

    private async void OnRetryRequested(object? sender, EventArgs e) => await _vm.LoadAsync();
    private async void OnSaveClicked(object sender, RoutedEventArgs e) => await _vm.SaveChangesAsync();

    private void OnBackToBoardClicked(object sender, RoutedEventArgs e)
    {
        var projId = _vm.Item?.ProjectId ?? string.Empty;
        _session.RouteDeepLink(DeepLinkRoute.ProjectBoard(projId));
    }

    private void OnStartThreadClicked(object sender, RoutedEventArgs e)
        => _session.RouteDeepLink(DeepLinkRoute.Thread("new"));

    private void OnTitleChanged(object sender, TextChangedEventArgs e) { if (!_suppressInput) _vm.TitleDraft = TitleBox.Text; }
    private void OnAssigneeChanged(object sender, TextChangedEventArgs e) { if (!_suppressInput) _vm.AssigneeDraft = AssigneeBox.Text; }
    private void OnDescriptionChanged(object sender, TextChangedEventArgs e) { if (!_suppressInput) _vm.DescriptionDraft = DescriptionBox.Text; }

    private void OnColumnChanged(object sender, SelectionChangedEventArgs e)
    {
        if (_suppressInput) return;
        if (ColumnCombo.SelectedItem is ComboBoxItem { Tag: string col }) _vm.ColumnDraft = col;
    }

    private void OnPriorityChanged(object sender, SelectionChangedEventArgs e)
    {
        if (_suppressInput) return;
        if (PriorityCombo.SelectedItem is ComboBoxItem { Tag: string prio }) _vm.PriorityDraft = prio;
    }

    private void OnAddCustomFieldClicked(object sender, RoutedEventArgs e)
    {
        if (!string.IsNullOrWhiteSpace(NewFieldKeyBox.Text))
        {
            _vm.AddOrUpdateCustomField(NewFieldKeyBox.Text, NewFieldValueBox.Text);
            NewFieldKeyBox.Text = string.Empty;
            NewFieldValueBox.Text = string.Empty;
            RefreshLocalization();
        }
    }

    private void OnRemoveCustomFieldClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string key } && !string.IsNullOrEmpty(key))
        {
            _vm.RemoveCustomField(key);
            RefreshLocalization();
        }
    }

    private void OnOpenLinkedThreadClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string threadId } && !string.IsNullOrEmpty(threadId))
        {
            _session.RouteDeepLink(DeepLinkRoute.Thread(threadId));
        }
    }

    private async void OnConflictKeepMineClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string field } && !string.IsNullOrEmpty(field))
        {
            await _vm.ResolveConflictAsync(field, SyncChoice.Local);
        }
    }

    private async void OnConflictUseRemoteClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string field } && !string.IsNullOrEmpty(field))
        {
            await _vm.ResolveConflictAsync(field, SyncChoice.Remote);
        }
    }
}
