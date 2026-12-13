// P17 Settings WinUI 3 code-behind (WP-156 + WP-185 + WP-186).

using GuildHall.App.Services;
using GuildHall.Core.L10n;
using GuildHall.Core.Net;
using GuildHall.Core.ViewModels.Admin;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace GuildHall.App.Pages.Admin;

/// <summary>P17 Settings page with role-gated Signing link card and Privacy &amp; Diagnostics.</summary>
public sealed partial class SettingsPage : UserControl
{
    private readonly AppSession _session;
    private readonly SettingsViewModel _viewModel;
    private bool _suppressToggle;

    public SettingsPage(AppSession session, SettingsViewModel? viewModel = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        var roles = session.IsAdmin ? MemberRoleSet.AdminPreset() : MemberRoleSet.MemberOnlyPreset();
        ISettingsServiceClient svc = session.RpcClient is not null
            ? new RpcSettingsServiceClient(session.RpcClient)
            : new FakeSettingsServiceClient();
        _viewModel = viewModel ?? new SettingsViewModel(svc, roles, session.CrashReporter);

        InitializeComponent();
        Loaded += OnLoaded;
        RefreshLocalization();
    }

    private async void OnLoaded(object sender, RoutedEventArgs e)
    {
        await _viewModel.LoadAsync();
        BindState();
    }

    public void RefreshLocalization()
    {
        var locale = _session.Locale;
        PageTitleText.Text = GuildL10n.Shared.Format(locale, "page.p17.title");
        PageSubtitleText.Text = _session.HubAddress;
        AppearanceHeading.Text = AdminL10n.Get(locale, "win.settings.appearance");
        LanguageHeading.Text = GuildL10n.Shared.Format(locale, "win.app.languageLabel");
        ThemeSystemItem.Content = AdminL10n.Get(locale, "win.settings.theme.system");
        ThemeLightItem.Content = AdminL10n.Get(locale, "win.settings.theme.light");
        ThemeDarkItem.Content = AdminL10n.Get(locale, "win.settings.theme.dark");

        SigningCardTitle.Text = AdminL10n.Get(locale, "win.settings.signing.cardTitle");
        SigningCardSubtitle.Text = AdminL10n.Get(locale, "win.settings.signing.cardSubtitle");
        OpenSigningButton.Content = AdminL10n.Get(locale, "win.settings.signing.open");

        DevicesHeading.Text = AdminL10n.Get(locale, "win.settings.devices");
        PrivacyDiagnosticsHeading.Text = AdminL10n.Get(locale, "win.settings.privacy.section");
        CrashReportsToggle.Header = AdminL10n.Get(locale, "win.settings.diag.switch");
        CrashReportsHelpText.Text = AdminL10n.Get(locale, "win.settings.diag.helpLine");
        CrashReportsAdminOffText.Text = AdminL10n.Get(locale, "win.settings.diag.adminOff");
        MyDiagnosticsHeading.Text = AdminL10n.Get(locale, "win.settings.diag.mineTitle");
        MyDiagnosticsEmptyText.Text = AdminL10n.Get(locale, "win.settings.diag.mineEmpty");
        DeleteAllDiagnosticsButton.Content = AdminL10n.Get(locale, "win.admin.deleteAll");

        BindState();
    }

    private void BindState()
    {
        var locale = _session.Locale;
        ErrorBanner.Visibility = string.IsNullOrEmpty(_viewModel.ErrorMessage) ? Visibility.Collapsed : Visibility.Visible;
        ErrorBannerText.Text = _viewModel.ErrorMessage ?? string.Empty;

        SigningLinkCard.Visibility = _viewModel.ShouldShowSigningCard ? Visibility.Visible : Visibility.Collapsed;
        if (_viewModel.ShouldShowSigningCard)
        {
            WindowsSigningChip.Label = _viewModel.WindowsSigningLabel(locale);
            SigningPinSummaryText.Text = _viewModel.SigningSummary is { } s
                ? $"devinfo pin: {s.DevinfoPinCommit}"
                : string.Empty;
        }

        DevicesList.ItemsSource = _viewModel.Devices.ToArray();

        SettingsWhatIsRecordedCard.Locale = locale;
        SettingsWhatIsRecordedCard.Snapshot = _viewModel.WhatIsRecordedSnapshot;

        _suppressToggle = true;
        CrashReportsToggle.IsOn = _viewModel.EffectiveCrashReportsEnabled;
        CrashReportsToggle.IsEnabled = _viewModel.AdminCrashReportsEnabled;
        CrashReportsAdminOffText.Visibility = _viewModel.AdminCrashReportsEnabled ? Visibility.Collapsed : Visibility.Visible;
        _suppressToggle = false;

        MyDiagnosticsList.ItemsSource = _viewModel.Diagnostics.ToArray();
        MyDiagnosticsEmptyText.Visibility = _viewModel.Diagnostics.Count == 0 ? Visibility.Visible : Visibility.Collapsed;
        DeleteAllDiagnosticsButton.IsEnabled = _viewModel.Diagnostics.Count > 0;
    }

    private void OnThemeSelectionChanged(object sender, SelectionChangedEventArgs e)
    {
        if (ThemeSelector.SelectedItem is ComboBoxItem item && item.Tag is string tag)
        {
            _viewModel.Appearance = tag switch
            {
                "light" => AppAppearancePreference.Light,
                "dark" => AppAppearancePreference.Dark,
                _ => AppAppearancePreference.System,
            };
        }
    }

    private async void OnLanguageSelectionChanged(object sender, SelectionChangedEventArgs e)
    {
        if (LanguageSelector.SelectedItem is ComboBoxItem item && item.Tag is string tag)
        {
            var next = GuildL10n.NormalizeLocale(tag);
            _session.Locale = next;
            await _viewModel.SaveLanguageAsync(next);
            RefreshLocalization();
        }
    }

    private void OnOpenSigningClicked(object sender, RoutedEventArgs e)
        => _session.RouteDeepLink(DeepLinkRoute.AdminPeople("signing"));

    private async void OnRevokeDeviceClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button btn && btn.Tag is string deviceId)
        {
            await _viewModel.RevokeDeviceAsync(deviceId);
            BindState();
        }
    }

    private async void OnCrashReportsToggled(object sender, RoutedEventArgs e)
    {
        if (_suppressToggle) return;
        await _viewModel.SetMyCrashReportingAsync(CrashReportsToggle.IsOn);
        BindState();
    }

    private void OnDiagnosticSelectionChanged(object sender, SelectionChangedEventArgs e)
    {
        if (MyDiagnosticsList.SelectedItem is MyDiagnosticReportItem item)
        {
            _viewModel.SelectedDiagnostic = item;
            DiagnosticDetailTitle.Text = $"{item.ErrorCode} · {item.Platform} · {item.AppVersion} ({item.BuildNumber})";
            DiagnosticDetailStack.Text = item.Stack;
            DiagnosticDetailCard.Visibility = Visibility.Visible;
        }
        else
        {
            DiagnosticDetailCard.Visibility = Visibility.Collapsed;
        }
    }

    private async void OnDeleteSingleDiagnosticClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button btn && btn.Tag is string id)
        {
            await _viewModel.DeleteDiagnosticAsync(id);
            BindState();
        }
    }

    private async void OnDeleteAllDiagnosticsClicked(object sender, RoutedEventArgs e)
    {
        var locale = _session.Locale;
        var dialog = new ContentDialog
        {
            Title = AdminL10n.Get(locale, "win.admin.deleteAll"),
            Content = _viewModel.DeleteAllConfirmationText(locale),
            PrimaryButtonText = AdminL10n.Get(locale, "win.admin.confirm"),
            CloseButtonText = AdminL10n.Get(locale, "win.admin.cancel"),
            XamlRoot = XamlRoot,
        };
        if (await dialog.ShowAsync() == ContentDialogResult.Primary)
        {
            await _viewModel.ConfirmDeleteAllDiagnosticsAsync();
            BindState();
        }
    }
}
