// P28 First-run Setup V6 Steps 6–13 + Summary & WP-306 Phase 3 walk-through code-behind (WP-197 / WP-306).

using GuildHall.App.Services;
using GuildHall.Core.L10n;
using GuildHall.Core.Net;
using GuildHall.Core.ViewModels.Admin;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace GuildHall.App.Pages.Admin;

/// <summary>P28 V6 extension steps 6–13 &amp; Phase 3 walk-through summary view.</summary>
public sealed partial class SetupWizardV6ExtensionView : UserControl
{
    private readonly AppSession _session;
    private readonly SetupWizardV6ExtensionViewModel _viewModel;

    public SetupWizardV6ExtensionView(AppSession session, SetupWizardV6ExtensionViewModel? viewModel = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        IAdminHubServiceClient hubSvc = session.RpcClient is not null
            ? new RpcAdminHubServiceClient(session.RpcClient)
            : new FakeAdminHubServiceClient();
        IAdminPeopleServiceClient peopleSvc = session.RpcClient is not null
            ? new RpcAdminPeopleServiceClient(session.RpcClient)
            : new FakeAdminPeopleServiceClient();
        _viewModel = viewModel ?? new SetupWizardV6ExtensionViewModel(hubSvc, peopleSvc);

        InitializeComponent();
        HydrateInputs();
        RefreshLocalization();
    }

    private void HydrateInputs()
    {
        BackupNameBox.Text = _viewModel.BackupTargetName;
        BackupPathBox.Text = _viewModel.BackupMountPath;
        NoticeEnBox.Text = _viewModel.NoticeTextEn;
        NoticeZhBox.Text = _viewModel.NoticeTextZh;
    }

    public void RefreshLocalization()
    {
        var locale = _session.Locale;
        var l10n = GuildL10n.Shared;

        TitleText.Text = l10n.Format(locale, "win.setup.v6Section");
        Step6Heading.Text = $"6 · {l10n.Format(locale, "setup.step.roles")}";
        SoloModeNoteText.Text = AdminL10n.Get(locale, "win.p28.step6.soloNote");
        SoloModeNoteText.Visibility = _viewModel.IsSoloMode ? Visibility.Visible : Visibility.Collapsed;
        ChairmanBox.Header = AdminL10n.Get(locale, "win.p28.step6.chairman");
        CtoBox.Header = AdminL10n.Get(locale, "win.p28.step6.cto");
        Step6CompleteButton.Content = l10n.Format(locale, "win.setup.completeStep");

        Step7Heading.Text = $"7 · {l10n.Format(locale, "setup.step.buildNode")}";
        Step7OpenWizardButton.Content = AdminL10n.Get(locale, "win.p18.tab.queue");
        Step7SkipButton.Content = l10n.Format(locale, "setup.later");

        Step8Heading.Text = $"8 · {l10n.Format(locale, "setup.step.archive")}";
        Step8TestButton.Content = l10n.Format(locale, "win.setup.testConnection");
        Step8CompleteButton.Content = l10n.Format(locale, "win.setup.completeStep");

        Step9Heading.Text = $"9 · {l10n.Format(locale, "setup.step.backup")}";
        Step9TestButton.Content = AdminL10n.Get(locale, "win.storage.testBackupNow");
        Step9CompleteButton.Content = l10n.Format(locale, "win.setup.completeStep");

        Step10Heading.Text = $"10 · {l10n.Format(locale, "setup.step.devAccounts")}";
        Step10OpenSigningButton.Content = AdminL10n.Get(locale, "win.settings.signing.open");
        Step10SkipButton.Content = l10n.Format(locale, "setup.later");

        Step11Heading.Text = $"11 · {l10n.Format(locale, "setup.step.ups")}";
        Step11StatusText.Text = _viewModel.UpsDetected
            ? $"UPS detected ({_viewModel.UpsPercent}%)"
            : AdminL10n.Get(locale, "win.p28.step11.noUps");
        Step11CheckButton.Content = l10n.Format(locale, "win.setup.testConnection");
        Step11SkipButton.Content = l10n.Format(locale, "setup.later");

        Step12Heading.Text = $"12 · {l10n.Format(locale, "setup.step.privacy")}";
        Step12DefaultsText.Text = "Active time: on · Crash reports: on · Prompt retention: 180 days · Crash report retention: 90 days";
        Step12PublishButton.Content = l10n.Format(locale, "win.setup.completeStep");

        Step13Heading.Text = $"13 · {l10n.Format(locale, "setup.step.budgets")}";
        Step13UnlimitedChip.Label = AdminL10n.UnlimitedLabel(locale);
        Step13SkipButton.Content = l10n.Format(locale, "win.setup.completeStep");

        SummaryHeading.Text = l10n.Format(locale, "page.p28.title");
        SummaryWarningsText.Text = _viewModel.OpenSummaryWarnings.Count == 0
            ? "All V6 setup checks clean."
            : string.Join("\n", _viewModel.OpenSummaryWarnings.Select(w => AdminL10n.Get(locale, w.MessageKey)));
        OpenWallsWalkthroughButton.Content = AdminL10n.Get(locale, "win.p28.summary.wallsLink");

        ValidationBanner.Visibility = string.IsNullOrEmpty(_viewModel.ValidationError) ? Visibility.Collapsed : Visibility.Visible;
        ValidationBannerText.Text = _viewModel.ValidationError ?? string.Empty;
    }

    private async void OnCompleteStep6Clicked(object sender, RoutedEventArgs e)
    {
        _viewModel.OwnerConfirmed = OwnerConfirmCheckBox.IsChecked == true;
        _viewModel.ChairmanFeishuAccount = ChairmanBox.Text;
        _viewModel.CtoFeishuAccount = CtoBox.Text;
        await _viewModel.CompleteStep6RolesAndOnDutyAsync();
        RefreshLocalization();
    }

    private void OnOpenBuildNodeWizardClicked(object sender, RoutedEventArgs e)
        => _session.RouteDeepLink(DeepLinkRoute.AdminHub("queue"));

    private async void OnSkipStep7Clicked(object sender, RoutedEventArgs e)
    {
        await _viewModel.CompleteStep7BuildNodeAsync(skip: true);
        RefreshLocalization();
    }

    private async void OnTestStep8Clicked(object sender, RoutedEventArgs e)
    {
        _viewModel.ArchiveUrl = ArchiveUrlBox.Text;
        var res = await _viewModel.TestStep8ArchiveRemoteAsync();
        Step8ResultText.Text = res.Summary;
        RefreshLocalization();
    }

    private async void OnCompleteStep8Clicked(object sender, RoutedEventArgs e)
    {
        await _viewModel.CompleteStep8ArchiveRemoteAsync(_session.Locale);
        RefreshLocalization();
    }

    private async void OnTestStep9Clicked(object sender, RoutedEventArgs e)
    {
        _viewModel.BackupTargetName = BackupNameBox.Text;
        _viewModel.BackupMountPath = BackupPathBox.Text;
        var res = await _viewModel.RunStep9BackupTestNowAsync();
        Step9ResultText.Text = res.Summary;
        RefreshLocalization();
    }

    private async void OnCompleteStep9Clicked(object sender, RoutedEventArgs e)
    {
        await _viewModel.CompleteStep9BackupTargetAsync(_session.Locale);
        RefreshLocalization();
    }

    private void OnOpenSigningTabClicked(object sender, RoutedEventArgs e)
        => _session.RouteDeepLink(DeepLinkRoute.AdminPeople("signing"));

    private async void OnSkipStep10Clicked(object sender, RoutedEventArgs e)
    {
        await _viewModel.CompleteStep10DeveloperAccountsAsync(skip: true);
        RefreshLocalization();
    }

    private async void OnCheckUpsClicked(object sender, RoutedEventArgs e)
    {
        await _viewModel.CheckStep11UpsAsync();
        RefreshLocalization();
    }

    private async void OnSkipStep11Clicked(object sender, RoutedEventArgs e)
    {
        await _viewModel.CompleteStep11UpsAsync(skip: true);
        RefreshLocalization();
    }

    private async void OnCompleteStep12Clicked(object sender, RoutedEventArgs e)
    {
        _viewModel.NoticeTextEn = NoticeEnBox.Text;
        _viewModel.NoticeTextZh = NoticeZhBox.Text;
        await _viewModel.CompleteStep12PrivacyAndDiagnosticsAsync();
        RefreshLocalization();
    }

    private async void OnCompleteStep13Clicked(object sender, RoutedEventArgs e)
    {
        await _viewModel.CompleteStep13BudgetsAsync(skip: true);
        RefreshLocalization();
    }

    private void OnOpenWallsClicked(object sender, RoutedEventArgs e)
        => _session.RouteDeepLink(DeepLinkRoute.AdminHub("walls"));
}
