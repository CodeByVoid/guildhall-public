// P24 Usage & Activity Ledger WinUI 3 code-behind (WP-221).
// Guarantees: permanent WhatIsRecordedCard, fair-use notice, Unlimited default, ZERO Q17 banner.

using GuildHall.App.Services;
using GuildHall.Core.L10n;
using GuildHall.Core.ViewModels.Admin;
using GuildHall.Core.ViewModels.Phase2;
using GuildHall.Design.Controls;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace GuildHall.App.Pages.Phase2;

/// <summary>P24 Usage &amp; Activity Ledger page with permanent WhatIsRecordedCard and Unlimited scope defaults.</summary>
public sealed partial class LedgerPage : UserControl
{
    private readonly AppSession _session;
    private readonly LedgerViewModel _viewModel;

    public LedgerPage(AppSession session, LedgerViewModel? viewModel = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        var roles = session.IsAdmin ? MemberRoleSet.AdminPreset() : MemberRoleSet.MemberOnlyPreset();
        ILedgerServiceClient svc = session.RpcClient is not null
            ? new RpcLedgerServiceClient(session.RpcClient)
            : new FakeLedgerServiceClient();
        _viewModel = viewModel ?? new LedgerViewModel(svc, roles, session.BuildWhatIsRecordedSnapshot());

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
        PageTitleText.Text = AdminL10n.Get(locale, "win.p24.title");
        FairUseNoticeText.Text = AdminL10n.Get(locale, "win.p24.fairUse");
        ExportCsvButton.Content = AdminL10n.Get(locale, "win.admin.exportCsv");
        MyLedgerHeading.Text = locale == GuildLocale.ZhHans ? "我的用量与活跃时间" : "My usage and active time";
        ScopesHeading.Text = locale == GuildLocale.ZhHans ? "范围用量与上限" : "Scope spend and limits";
        TeamLedgerHeading.Text = locale == GuildLocale.ZhHans ? "团队台账" : "Team ledger";
        ToggleTeamButton.Content = _viewModel.ShowTeamMode
            ? (locale == GuildLocale.ZhHans ? "隐藏团队" : "Hide team")
            : (locale == GuildLocale.ZhHans ? "查看团队" : "Show team");
        BindState();
    }

    private void BindState()
    {
        var locale = _session.Locale;

        // Permanent WhatIsRecordedCard always receives the latest live snapshot.
        LedgerWhatIsRecordedCard.Locale = locale;
        LedgerWhatIsRecordedCard.Snapshot = _viewModel.WhatIsRecordedSnapshot;

        ToggleTeamButton.Visibility = _viewModel.CanViewTeamLedger ? Visibility.Visible : Visibility.Collapsed;
        ExportCsvButton.Visibility = _viewModel.CanExportCsv ? Visibility.Visible : Visibility.Collapsed;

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

        PageStateHost.State = FourStateMode.Content;

        if (_viewModel.ActiveTimeEnabled)
        {
            var my = _viewModel.Snapshot.MyLedger;
            ActiveTimeSummaryText.Text = my is not null
                ? $"{my.MemberName} · {my.TotalActiveMinutes} min · {my.TotalPrompts} prompts · {my.TotalTurns} turns · {AdminL10n.FormatMicroUsd(my.TotalCostMicro)}"
                : string.Empty;
        }
        else
        {
            ActiveTimeSummaryText.Text = AdminL10n.Get(locale, "win.p15.activeTimeDisabled");
        }

        MyDaysList.ItemsSource = _viewModel.Snapshot.MyLedger?.Days
            .Select(d => _viewModel.ActiveTimeEnabled
                ? $"{d.Date} · {d.ActiveMinutes} min · {d.Prompts} prompts · {d.Turns} turns · {AdminL10n.FormatMicroUsd(d.CostMicro)}"
                : $"{d.Date} · {d.Prompts} prompts · {d.Turns} turns · {AdminL10n.FormatMicroUsd(d.CostMicro)}")
            .ToArray() ?? Array.Empty<string>();

        ScopesList.ItemsSource = _viewModel.Snapshot.ScopeSummaries
            .Select(s => $"{s.DisplayName} ({s.ScopeKind}) · {AdminL10n.FormatMicroUsd(s.SpendMicro)} / {(s.LimitMicro.HasValue ? AdminL10n.FormatMicroUsd(s.LimitMicro.Value) : AdminL10n.UnlimitedLabel(locale))}")
            .ToArray();

        TeamLedgerCard.Visibility = _viewModel.ShowTeamMode ? Visibility.Visible : Visibility.Collapsed;
        TeamLedgersList.ItemsSource = _viewModel.Snapshot.TeamLedgers
            .Select(m => _viewModel.ActiveTimeEnabled
                ? $"{m.MemberName} · {m.TotalActiveMinutes} min · {m.TotalTurns} turns · {AdminL10n.FormatMicroUsd(m.TotalCostMicro)}"
                : $"{m.MemberName} · {m.TotalTurns} turns · {AdminL10n.FormatMicroUsd(m.TotalCostMicro)}")
            .ToArray();

        ExportStatusText.Visibility = string.IsNullOrEmpty(_viewModel.LastExportFileName) ? Visibility.Collapsed : Visibility.Visible;
        ExportStatusText.Text = _viewModel.LastExportFileName is null ? string.Empty : $"Exported: {_viewModel.LastExportFileName}";
    }

    private void OnToggleTeamClicked(object sender, RoutedEventArgs e)
    {
        _viewModel.ShowTeamMode = !_viewModel.ShowTeamMode;
        RefreshLocalization();
    }

    private async void OnExportCsvClicked(object sender, RoutedEventArgs e)
    {
        await _viewModel.ExportCsvAsync();
        BindState();
    }

    private async void OnRetryRequested(object? sender, EventArgs e)
    {
        await _viewModel.LoadAsync();
        BindState();
    }
}
