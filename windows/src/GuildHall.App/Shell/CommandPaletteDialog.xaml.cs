// Ctrl+K Command Palette dialog (Dev Plan §8.3, §14.1 P16, WP-151).

using GuildHall.Core.L10n;
using GuildHall.Core.Net;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;
using Microsoft.UI.Xaml.Input;
using Windows.System;

namespace GuildHall.App.Shell;

/// <summary>One actionable command entry shown in <see cref="CommandPaletteDialog"/>.</summary>
public sealed record CommandPaletteItem(
    string Id,
    string Title,
    string Subtitle,
    string Shortcut,
    DeepLinkRoute? Route = null,
    string? ActionId = null);

/// <summary>Quick keyboard command palette opened with <c>Ctrl+K</c>.</summary>
public sealed partial class CommandPaletteDialog : ContentDialog
{
    private readonly IReadOnlyList<CommandPaletteItem> _allItems;
    private readonly GuildLocale _locale;

    public CommandPaletteDialog(IReadOnlyList<CommandPaletteItem> items, GuildLocale locale)
    {
        _allItems = items ?? throw new ArgumentNullException(nameof(items));
        _locale = locale;

        InitializeComponent();

        var l10n = GuildL10n.Shared;
        Title = l10n.Format(_locale, "win.app.commandPalette");
        SearchBox.PlaceholderText = l10n.Format(_locale, "win.app.commandPalette.placeholder");
        EmptyResultsText.Text = l10n.Format(_locale, "win.app.commandPalette.empty");
        CloseButtonText = l10n.Format(_locale, "common.close");

        ApplyFilter(string.Empty);
    }

    public CommandPaletteItem? SelectedCommand { get; private set; }

    private void ApplyFilter(string query)
    {
        var trimmed = query?.Trim() ?? string.Empty;
        var filtered = string.IsNullOrEmpty(trimmed)
            ? _allItems
            : _allItems.Where(item =>
                item.Title.Contains(trimmed, StringComparison.OrdinalIgnoreCase) ||
                item.Subtitle.Contains(trimmed, StringComparison.OrdinalIgnoreCase) ||
                item.Id.Contains(trimmed, StringComparison.OrdinalIgnoreCase)).ToArray();

        ResultsList.ItemsSource = filtered;
        EmptyResultsText.Visibility = filtered.Count == 0 ? Visibility.Visible : Visibility.Collapsed;
        if (filtered.Count > 0)
        {
            ResultsList.SelectedIndex = 0;
        }
    }

    private void OnSearchTextChanged(object sender, TextChangedEventArgs e)
        => ApplyFilter(SearchBox.Text);

    private void OnSearchKeyDown(object sender, KeyRoutedEventArgs e)
    {
        if (e.Key == VirtualKey.Enter && ResultsList.SelectedItem is CommandPaletteItem item)
        {
            SelectedCommand = item;
            Hide();
            e.Handled = true;
        }
    }

    private void OnItemClicked(object sender, ItemClickEventArgs e)
    {
        if (e.ClickedItem is CommandPaletteItem item)
        {
            SelectedCommand = item;
            Hide();
        }
    }
}
