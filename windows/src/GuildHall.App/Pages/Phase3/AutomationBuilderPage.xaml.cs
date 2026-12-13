// P11 Automation Builder + P8 Meeting-Notes Proposals WinUI 3 code-behind (WP-306).

using GuildHall.App.Services;
using GuildHall.Core.L10n;
using GuildHall.Core.Stores;
using GuildHall.Core.ViewModels.Admin;
using GuildHall.Core.ViewModels.Phase3;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace GuildHall.App.Pages.Phase3;

/// <summary>P11 Automation Builder page with Save draft -> Run test -> Publish gating and P8 proposal confirmation.</summary>
public sealed partial class AutomationBuilderPage : UserControl
{
    private readonly AppSession _session;
    private readonly AutomationBuilderViewModel _viewModel;
    private bool _suppressSelection;

    public AutomationBuilderPage(AppSession session, AutomationBuilderViewModel? viewModel = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        IAutomationServiceClient svc = session.RpcClient is not null
            ? new RpcAutomationServiceClient(session.RpcClient)
            : new FakeAutomationServiceClient();
        _viewModel = viewModel ?? new AutomationBuilderViewModel(svc);

        InitializeComponent();
        Loaded += OnLoaded;
        RefreshLocalization();
    }

    private async void OnLoaded(object sender, RoutedEventArgs e)
    {
        await _viewModel.LoadTemplatesAsync();
        BindState();
    }

    public void RefreshLocalization()
    {
        var locale = _session.Locale;
        PageTitleText.Text = AdminL10n.Get(locale, "win.p11.title");
        SaveDraftButton.Content = AdminL10n.Get(locale, "win.p11.saveDraft");
        TestRunButton.Content = AdminL10n.Get(locale, "win.p11.testRun");
        PublishButton.Content = AdminL10n.Get(locale, "win.p11.publish");
        ConfirmProposalsButton.Content = AdminL10n.Get(locale, "win.p11.p8ConfirmSelected");
        TemplatesHeading.Text = locale == GuildLocale.ZhHans ? "从模板开始" : "Start from a template";
        ApplyTemplateButton.Content = locale == GuildLocale.ZhHans ? "应用模板" : "Apply template";
        DetailsHeading.Text = locale == GuildLocale.ZhHans ? "基本信息与自主级别（L0–L2）" : "Details and autonomy level (L0–L2)";
        TriggersHeading.Text = locale == GuildLocale.ZhHans ? "触发器" : "Triggers";
        StepsHeading.Text = locale == GuildLocale.ZhHans ? "步骤" : "Steps";
        TestRunHeading.Text = locale == GuildLocale.ZhHans ? "最近一次测试运行" : "Latest test run";
        ProposalsHeading.Text = locale == GuildLocale.ZhHans ? "P8 会议纪要提案（需人工确认）" : "P8 meeting-notes proposals (human confirmation required)";
        BudgetDefaultText.Text = $"Budget: {AdminL10n.UnlimitedLabel(locale)}";
        BindState();
    }

    private void BindState()
    {
        var locale = _session.Locale;
        ErrorBanner.Visibility = string.IsNullOrEmpty(_viewModel.ErrorMessage) ? Visibility.Collapsed : Visibility.Visible;
        ErrorBannerText.Text = _viewModel.ErrorMessage ?? string.Empty;

        LifecycleStateChip.Label = _viewModel.State.ToString();
        LifecycleStateChip.Tone = _viewModel.State switch
        {
            AutomationLifecycleState.Published => StatusChipTone.Success,
            AutomationLifecycleState.Testing => StatusChipTone.Info,
            AutomationLifecycleState.Paused => StatusChipTone.Warning,
            _ => StatusChipTone.Neutral,
        };

        VersionSummaryText.Text = $"v{_viewModel.Version} · tested v{_viewModel.TestedVersion} · {_viewModel.Autonomy}";
        PublishButton.IsEnabled = _viewModel.CanPublish;

        TemplatePicker.ItemsSource = _viewModel.Templates.Select(static t => t.Name).ToArray();
        if (string.IsNullOrEmpty(NameBox.Text) && !string.IsNullOrEmpty(_viewModel.Name))
        {
            NameBox.Text = _viewModel.Name;
            DescriptionBox.Text = _viewModel.Description;
        }

        _suppressSelection = true;
        AutonomySelector.SelectedIndex = _viewModel.Autonomy switch
        {
            AutomationAutonomyLevel.L1 => 1,
            AutomationAutonomyLevel.L2 => 2,
            _ => 0,
        };
        _suppressSelection = false;

        TriggersList.ItemsSource = _viewModel.Triggers.Select(t => $"{t.Kind} · {t.Cron}{t.EventType}{t.Branch}").ToArray();
        StepsList.ItemsSource = _viewModel.Steps.Select(s => $"{s.Name} ({s.Kind}) · {s.Profile}").ToArray();

        if (_viewModel.LastTestRun is { } run)
        {
            TestRunCard.Visibility = Visibility.Visible;
            TestRunSummaryText.Text = $"v{run.Version} · {run.State} · {run.Summary}";
        }
        else
        {
            TestRunCard.Visibility = Visibility.Collapsed;
        }

        if (_viewModel.PendingProposals is { } batch)
        {
            ProposalsCard.Visibility = Visibility.Visible;
            ProposalsSourceText.Text = batch.SourceLabel;
            ProposalsStateChip.Label = batch.ConfirmedAtMs.HasValue
                ? (locale == GuildLocale.ZhHans ? "已确认" : "Confirmed")
                : (locale == GuildLocale.ZhHans ? "待确认" : "Pending review");
            ProposalsStateChip.Tone = batch.ConfirmedAtMs.HasValue ? StatusChipTone.Success : StatusChipTone.Warning;
            ProposalsList.ItemsSource = batch.Proposals.Select(p => $"[{p.Kind}] {p.Title} — {p.Summary}").ToArray();
            ProposalsList.SelectAll();
            ConfirmProposalsButton.IsEnabled = !batch.ConfirmedAtMs.HasValue;
        }
        else
        {
            ProposalsCard.Visibility = Visibility.Collapsed;
        }
    }

    private void SyncInputsToViewModel()
    {
        _viewModel.Name = NameBox.Text.Trim();
        _viewModel.Description = DescriptionBox.Text.Trim();
    }

    private void OnApplyTemplateClicked(object sender, RoutedEventArgs e)
    {
        if (TemplatePicker.SelectedIndex >= 0 && TemplatePicker.SelectedIndex < _viewModel.Templates.Count)
        {
            _viewModel.ApplyTemplate(_viewModel.Templates[TemplatePicker.SelectedIndex]);
            NameBox.Text = _viewModel.Name;
            DescriptionBox.Text = _viewModel.Description;
            BindState();
        }
    }

    private void OnAutonomySelectionChanged(object sender, SelectionChangedEventArgs e)
    {
        if (_suppressSelection) return;
        if (AutonomySelector.SelectedItem is ComboBoxItem item && item.Tag is string tag)
        {
            _viewModel.Autonomy = tag switch
            {
                "L1" => AutomationAutonomyLevel.L1,
                "L2" => AutomationAutonomyLevel.L2,
                _ => AutomationAutonomyLevel.L0,
            };
            BindState();
        }
    }

    private async void OnSaveDraftClicked(object sender, RoutedEventArgs e)
    {
        SyncInputsToViewModel();
        await _viewModel.SaveDraftAsync();
        BindState();
    }

    private async void OnTestRunClicked(object sender, RoutedEventArgs e)
    {
        SyncInputsToViewModel();
        await _viewModel.RunTestAsync();
        BindState();
    }

    private async void OnPublishClicked(object sender, RoutedEventArgs e)
    {
        await _viewModel.PublishAsync(_session.Locale);
        BindState();
    }

    private async void OnConfirmProposalsClicked(object sender, RoutedEventArgs e)
    {
        if (_viewModel.PendingProposals is null) return;
        var ids = _viewModel.PendingProposals.Proposals.Select(static p => p.Id).ToArray();
        await _viewModel.ConfirmSelectedProposalsAsync(ids);
        BindState();
    }
}
