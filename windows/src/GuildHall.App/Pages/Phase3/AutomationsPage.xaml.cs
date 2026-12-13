// P10 Automations WinUI 3 code-behind (WP-306).

using GuildHall.App.Services;
using GuildHall.Core.L10n;
using GuildHall.Core.ViewModels.Admin;
using GuildHall.Core.ViewModels.Phase3;
using GuildHall.Design.Controls;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace GuildHall.App.Pages.Phase3;

/// <summary>P10 Automations list page with owner, state, Unlimited budget, kill-switch indicator, and Pause/Resume.</summary>
public sealed partial class AutomationsPage : UserControl
{
    private readonly AppSession _session;
    private readonly AutomationsViewModel _viewModel;

    public AutomationsPage(AppSession session, AutomationsViewModel? viewModel = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        IAutomationServiceClient svc = session.RpcClient is not null
            ? new RpcAutomationServiceClient(session.RpcClient)
            : new FakeAutomationServiceClient();
        _viewModel = viewModel ?? new AutomationsViewModel(svc);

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
        PageTitleText.Text = AdminL10n.Get(locale, "win.p10.title");
        SubtitleText.Text = locale == GuildLocale.ZhHans
            ? "展示自动化负责人、运行状态、预算上限（默认不限）和急停开关状态。"
            : "Owner, lifecycle state, nullable budget cap (Unlimited default), and kill-switch state.";
        RefreshButton.Content = AdminL10n.Get(locale, "win.admin.refresh");
        PauseSelectedButton.Content = AdminL10n.Get(locale, "win.p10.pause");
        ResumeSelectedButton.Content = AdminL10n.Get(locale, "win.p10.resume");
        PageStateHost.Locale = locale;
        PageStateHost.EmptyTitle = AdminL10n.Get(locale, "win.p10.empty");
        BindState();
    }

    private void BindState()
    {
        var locale = _session.Locale;
        if (!string.IsNullOrEmpty(_viewModel.ErrorMessage))
        {
            PageStateHost.State = FourStateMode.Error;
            PageStateHost.ErrorMessage = _viewModel.ErrorMessage;
            return;
        }

        if (_viewModel.IsLoading)
        {
            PageStateHost.State = FourStateMode.Loading;
            return;
        }

        PageStateHost.State = _viewModel.Automations.Count == 0 ? FourStateMode.Empty : FourStateMode.Content;
        AutomationsList.ItemsSource = _viewModel.Automations
            .Select(a =>
            {
                var budget = a.BudgetCapMicro.HasValue ? AdminL10n.FormatMicroUsd(a.BudgetCapMicro.Value) : AdminL10n.UnlimitedLabel(locale);
                var ks = string.IsNullOrEmpty(a.KillSwitchPausedScope) ? string.Empty : $" · Kill switch ({a.KillSwitchPausedScope})";
                return $"{a.Name} · v{a.Version} · {a.State} · {a.Autonomy} · Owner: {a.OwnerName} · Budget: {budget}{ks}";
            })
            .ToArray();

        UpdateActionButtons();
    }

    private void UpdateActionButtons()
    {
        var idx = AutomationsList.SelectedIndex;
        var selected = idx >= 0 && idx < _viewModel.Automations.Count ? _viewModel.Automations[idx] : null;
        PauseSelectedButton.IsEnabled = selected is not null && selected.State != AutomationLifecycleState.Paused;
        ResumeSelectedButton.IsEnabled = selected is not null && selected.State == AutomationLifecycleState.Paused;
    }

    private void OnAutomationSelectionChanged(object sender, SelectionChangedEventArgs e)
        => UpdateActionButtons();

    private async void OnPauseSelectedClicked(object sender, RoutedEventArgs e)
    {
        if (AutomationsList.SelectedIndex >= 0 && AutomationsList.SelectedIndex < _viewModel.Automations.Count)
        {
            await _viewModel.PauseAsync(_viewModel.Automations[AutomationsList.SelectedIndex].Id);
            BindState();
        }
    }

    private async void OnResumeSelectedClicked(object sender, RoutedEventArgs e)
    {
        if (AutomationsList.SelectedIndex >= 0 && AutomationsList.SelectedIndex < _viewModel.Automations.Count)
        {
            await _viewModel.ResumeAsync(_viewModel.Automations[AutomationsList.SelectedIndex].Id);
            BindState();
        }
    }

    private async void OnRefreshClicked(object sender, RoutedEventArgs e)
    {
        await _viewModel.LoadAsync();
        BindState();
    }

    private async void OnRetryRequested(object? sender, EventArgs e)
    {
        await _viewModel.LoadAsync();
        BindState();
    }
}
