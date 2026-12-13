// Global header Hub Status Indicator + Detail Flyout (Dev Plan §7.13, §8.1, §8.3; R48; WP-151/WP-196).
// Completely Collapsed when healthy so zero header space is reserved.

using GuildHall.Core.L10n;
using GuildHall.Core.Stores;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Automation;
using Microsoft.UI.Xaml.Controls;

namespace GuildHall.Design.Controls;

/// <summary>Compact global title-bar Hub Status Indicator with detail flyout.</summary>
public sealed partial class HubStatusIndicator : UserControl
{
    private HubStatusStore? _store;
    private GuildLocale _locale = GuildLocale.En;
    private bool _isAdmin;

    public HubStatusIndicator()
    {
        InitializeComponent();
    }

    public event EventHandler? OpenAdminHubRequested;

    public void Bind(HubStatusStore store, GuildLocale locale, bool isAdmin)
    {
        if (_store is not null)
        {
            _store.PropertyChanged -= OnStorePropertyChanged;
        }

        _store = store ?? throw new ArgumentNullException(nameof(store));
        _locale = locale;
        _isAdmin = isAdmin;
        _store.PropertyChanged += OnStorePropertyChanged;
        Refresh();
    }

    public void UpdateContext(GuildLocale locale, bool isAdmin)
    {
        _locale = locale;
        _isAdmin = isAdmin;
        Refresh();
    }

    public void Refresh()
    {
        if (_store is null)
        {
            Visibility = Visibility.Collapsed;
            return;
        }

        var model = _store.BuildIndicatorModel(_locale, _isAdmin);
        if (!model.Visible)
        {
            Visibility = Visibility.Collapsed;
            return;
        }

        Visibility = Visibility.Visible;
        PrimaryChip.Label = model.ChipText;
        PrimaryChip.Tone = model.Tone;
        PrimaryChip.IconKey = model.IconKey;

        if (!string.IsNullOrEmpty(model.ExtraBadgeText))
        {
            ExtraBadgeText.Text = model.ExtraBadgeText;
            ExtraBadgeBorder.Visibility = Visibility.Visible;
        }
        else
        {
            ExtraBadgeBorder.Visibility = Visibility.Collapsed;
        }

        AutomationProperties.SetName(IndicatorButton, model.AccessibilityLabel);
        FlyoutTitleText.Text = GuildL10n.Shared.Format(_locale, "hub.status.menuItem");

        var (profileLabel, profileTooltip, profileTone) = _store.GetProfileChipPresentation(_locale);
        ProfileChip.Label = profileLabel;
        ProfileChip.Tone = profileTone;
        ToolTipService.SetToolTip(ProfileChip, profileTooltip);

        ReasonsList.ItemsSource = model.Reasons;

        OpenAdminButton.Content = GuildL10n.Shared.Format(_locale, "hub.status.openAdmin");
        OpenAdminButton.Visibility = _isAdmin ? Visibility.Visible : Visibility.Collapsed;
    }

    private void OnStorePropertyChanged(object? sender, System.ComponentModel.PropertyChangedEventArgs e)
    {
        if (DispatcherQueue is { } dq && !dq.HasThreadAccess)
        {
            dq.TryEnqueue(Refresh);
        }
        else
        {
            Refresh();
        }
    }

    private void OnOpenAdminClicked(object sender, RoutedEventArgs e)
    {
        IndicatorButton.Flyout?.Hide();
        OpenAdminHubRequested?.Invoke(this, EventArgs.Empty);
    }
}
