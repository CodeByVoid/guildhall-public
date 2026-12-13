// P15 Team Dashboard WinUI 3 code-behind (WP-221).

using GuildHall.App.Services;
using GuildHall.Core.L10n;
using GuildHall.Core.ViewModels.Admin;
using GuildHall.Core.ViewModels.Phase2;
using GuildHall.Design.Controls;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace GuildHall.App.Pages.Phase2;

/// <summary>P15 Team Dashboard page (Today + D2 shared-only drilldown).</summary>
public sealed partial class TeamDashboardPage : UserControl
{
    private readonly AppSession _session;
    private readonly TeamDashboardViewModel _viewModel;

    public TeamDashboardPage(AppSession session, TeamDashboardViewModel? viewModel = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        var roles = session.IsAdmin ? MemberRoleSet.AdminPreset() : MemberRoleSet.MemberOnlyPreset();
        ITeamDashboardServiceClient svc = session.RpcClient is not null
            ? new RpcTeamDashboardServiceClient(session.RpcClient)
            : new FakeTeamDashboardServiceClient();
        var activeTimeEnabled = session.BuildWhatIsRecordedSnapshot().ActiveTimeEnabled;
        _viewModel = viewModel ?? new TeamDashboardViewModel(svc, roles, activeTimeEnabled);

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
        PageTitleText.Text = AdminL10n.Get(locale, "win.p15.title");
        RefreshButton.Content = AdminL10n.Get(locale, "win.admin.refresh");
        NoAccessText.Text = AdminL10n.Get(locale, "win.p15.noAccess");
        ActiveTimeDisabledText.Text = AdminL10n.Get(locale, "win.p15.activeTimeDisabled");
        MembersHeading.Text = locale == GuildLocale.ZhHans ? "成员今日概览" : "Members today";
        ProjectsHeading.Text = locale == GuildLocale.ZhHans ? "项目今日概览" : "Projects today";
        DrilldownTitleText.Text = locale == GuildLocale.ZhHans ? "下钻详情" : "Drill-down";
        DrilldownD2NoticeText.Text = AdminL10n.Get(locale, "win.p14.privateExcluded");
        DrilldownThreadsHeading.Text = locale == GuildLocale.ZhHans ? "共享线程（不含私有）" : "Shared threads (private excluded)";
        BindState();
    }

    private void BindState()
    {
        var locale = _session.Locale;
        PageDateText.Text = _viewModel.Today.Date;

        if (!_viewModel.CanViewTeamDashboard)
        {
            NoAccessCard.Visibility = Visibility.Visible;
            PageStateHost.Visibility = Visibility.Collapsed;
            ActiveTimeDisabledBanner.Visibility = Visibility.Collapsed;
            return;
        }

        NoAccessCard.Visibility = Visibility.Collapsed;
        PageStateHost.Visibility = Visibility.Visible;
        ActiveTimeDisabledBanner.Visibility = _viewModel.ActiveTimeEnabled ? Visibility.Collapsed : Visibility.Visible;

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

        PageStateHost.State = _viewModel.Today.Members.Count == 0 && _viewModel.Today.Projects.Count == 0
            ? FourStateMode.Empty
            : FourStateMode.Content;

        MembersList.ItemsSource = _viewModel.Today.Members
            .Select(m => _viewModel.ActiveTimeEnabled
                ? $"{m.Name} · {m.ActiveMinutes} min · {m.Prompts} prompts · {m.Turns} turns · {m.Jobs} jobs"
                : $"{m.Name} · {m.Prompts} prompts · {m.Turns} turns · {m.Jobs} jobs")
            .ToArray();

        ProjectsList.ItemsSource = _viewModel.Today.Projects
            .Select(p => $"{p.Name} · {p.Turns} turns · {p.Jobs} jobs · {AdminL10n.FormatMicroUsd(p.SpendMicro)}")
            .ToArray();

        if (_viewModel.SelectedDrilldown is { } dd)
        {
            DrilldownTitleText.Text = $"{dd.SubjectKind}: {dd.SubjectLabel}";
            DrilldownDaysList.ItemsSource = dd.Days
                .Select(d => _viewModel.ActiveTimeEnabled
                    ? $"{d.Date} · {d.ActiveMinutes} min · {d.Turns} turns · {AdminL10n.FormatMicroUsd(d.SpendMicro)}"
                    : $"{d.Date} · {d.Turns} turns · {AdminL10n.FormatMicroUsd(d.SpendMicro)}")
                .ToArray();
            DrilldownSharedThreadsList.ItemsSource = dd.SharedThreadIds.ToArray();
        }
        else
        {
            DrilldownTitleText.Text = locale == GuildLocale.ZhHans ? "选择成员或项目查看下钻" : "Select a member or project for drill-down";
            DrilldownDaysList.ItemsSource = Array.Empty<string>();
            DrilldownSharedThreadsList.ItemsSource = Array.Empty<string>();
        }
    }

    private async void OnMemberSelected(object sender, SelectionChangedEventArgs e)
    {
        if (MembersList.SelectedIndex >= 0 && MembersList.SelectedIndex < _viewModel.Today.Members.Count)
        {
            var member = _viewModel.Today.Members[MembersList.SelectedIndex];
            await _viewModel.OpenDrilldownAsync(member.MemberId, isProject: false);
            BindState();
        }
    }

    private async void OnProjectSelected(object sender, SelectionChangedEventArgs e)
    {
        if (ProjectsList.SelectedIndex >= 0 && ProjectsList.SelectedIndex < _viewModel.Today.Projects.Count)
        {
            var project = _viewModel.Today.Projects[ProjectsList.SelectedIndex];
            await _viewModel.OpenDrilldownAsync(project.ProjectId, isProject: true);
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
