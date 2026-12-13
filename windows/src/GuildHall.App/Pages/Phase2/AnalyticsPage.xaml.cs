// P14 Analytics WinUI 3 code-behind (WP-221).

using System.Globalization;
using GuildHall.App.Services;
using GuildHall.Core.ViewModels.Admin;
using GuildHall.Core.ViewModels.Phase2;
using GuildHall.Design.Controls;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace GuildHall.App.Pages.Phase2;

/// <summary>P14 Analytics page showing velocity, p50/p95 queue wait, and hub/node/cloud routes.</summary>
public sealed partial class AnalyticsPage : UserControl
{
    private readonly AppSession _session;
    private readonly AnalyticsViewModel _viewModel;

    public AnalyticsPage(AppSession session, AnalyticsViewModel? viewModel = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        IAnalyticsServiceClient svc = session.RpcClient is not null
            ? new RpcAnalyticsServiceClient(session.RpcClient)
            : new FakeAnalyticsServiceClient();
        _viewModel = viewModel ?? new AnalyticsViewModel(svc);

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
        PageTitleText.Text = AdminL10n.Get(locale, "win.p14.title");
        PrivateExcludedNoticeText.Text = AdminL10n.Get(locale, "win.p14.privateExcluded");
        RefreshButton.Content = AdminL10n.Get(locale, "win.admin.refresh");
        TotalTurnsLabel.Text = locale == Core.L10n.GuildLocale.ZhHans ? "共享轮次" : "Shared turns";
        TotalBuildsLabel.Text = locale == Core.L10n.GuildLocale.ZhHans ? "共享构建" : "Shared builds";
        QueueP50Label.Text = locale == Core.L10n.GuildLocale.ZhHans ? "队列等待 p50" : "Queue wait p50";
        QueueP95Label.Text = locale == Core.L10n.GuildLocale.ZhHans ? "队列等待 p95" : "Queue wait p95";
        VelocityHeading.Text = locale == Core.L10n.GuildLocale.ZhHans ? "项目速率" : "Project velocity";
        RouteBreakdownHeading.Text = locale == Core.L10n.GuildLocale.ZhHans ? "构建路由分布" : "Route breakdown";
        DateFilterBox.Text = _viewModel.SelectedDate;
        BindState();
    }

    private void BindState()
    {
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

        var snap = _viewModel.Snapshot;
        PageStateHost.State = snap.ProjectVelocities.Count == 0 && snap.RouteBreakdown.Count == 0
            ? FourStateMode.Empty
            : FourStateMode.Content;

        TotalTurnsValue.Text = snap.TotalTurns.ToString(CultureInfo.InvariantCulture);
        TotalBuildsValue.Text = snap.TotalBuilds.ToString(CultureInfo.InvariantCulture);
        QueueP50Value.Text = $"{snap.QueueWaitP50Seconds}s";
        QueueP95Value.Text = $"{snap.QueueWaitP95Seconds}s";

        ProjectVelocityList.ItemsSource = snap.ProjectVelocities
            .Select(p => $"{p.ProjectName} · {p.SharedTurns} turns · {p.SharedBuilds} builds ({p.SuccessRatePercent}% ok) · {AdminL10n.FormatMicroUsd(p.SpendMicro)}")
            .ToArray();
        RouteBreakdownList.ItemsSource = snap.RouteBreakdown
            .Select(r => $"{r.RouteLabel} · {r.JobCount} jobs · avg wait {r.AvgWaitSeconds}s")
            .ToArray();
    }

    private async void OnRefreshClicked(object sender, RoutedEventArgs e)
    {
        if (!string.IsNullOrWhiteSpace(DateFilterBox.Text))
        {
            _viewModel.SelectedDate = DateFilterBox.Text.Trim();
        }

        await _viewModel.LoadAsync();
        BindState();
    }

    private async void OnRetryRequested(object? sender, EventArgs e)
    {
        await _viewModel.LoadAsync();
        BindState();
    }
}
