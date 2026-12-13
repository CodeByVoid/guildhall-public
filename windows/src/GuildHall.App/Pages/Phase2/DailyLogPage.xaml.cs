// P25 Daily Log & Daily Updates WinUI 3 code-behind (WP-156 + WP-221).

using GuildHall.App.Services;
using GuildHall.Core.L10n;
using GuildHall.Core.Stores;
using GuildHall.Core.ViewModels.Admin;
using GuildHall.Core.ViewModels.Phase2;
using GuildHall.Design.Controls;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace GuildHall.App.Pages.Phase2;

/// <summary>P25 Daily Log &amp; 08:05 personal daily update draft editor page.</summary>
public sealed partial class DailyLogPage : UserControl
{
    private readonly AppSession _session;
    private readonly DailyLogViewModel _viewModel;

    public DailyLogPage(AppSession session, string projectId = "prj_core", string? date = null, DailyLogViewModel? viewModel = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        IDailyLogServiceClient svc = session.RpcClient is not null
            ? new RpcDailyLogServiceClient(session.RpcClient)
            : new FakeDailyLogServiceClient();
        _viewModel = viewModel ?? new DailyLogViewModel(svc, projectId, date);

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
        PageTitleText.Text = AdminL10n.Get(locale, "win.p25.title");
        DailyUpdateHeading.Text = locale == GuildLocale.ZhHans ? "08:05 个人日报草稿" : "08:05 personal daily update draft";
        ConfirmAndPostButton.Content = AdminL10n.Get(locale, "win.p25.confirmPost");
        BindState();
    }

    private void BindState()
    {
        var locale = _session.Locale;
        SelectedDateText.Text = _viewModel.SelectedDate;
        SummaryText.Text = _viewModel.DailySummary;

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
        EntriesList.ItemsSource = _viewModel.FilteredEntries
            .Select(e => $"[{e.Kind}] {e.Ref} — {e.Body}")
            .ToArray();

        DailyUpdateEditorBox.Text = _viewModel.DailyUpdateEditText;
        var confirmed = _viewModel.DailyUpdateDraft?.Confirmed == true;
        DailyUpdateStateChip.Label = confirmed
            ? AdminL10n.Get(locale, "win.p25.confirmed")
            : (locale == GuildLocale.ZhHans ? "待确认" : "Draft");
        DailyUpdateStateChip.Tone = confirmed ? StatusChipTone.Success : StatusChipTone.Info;
        ConfirmAndPostButton.IsEnabled = !_viewModel.IsConfirming && _viewModel.DailyUpdateDraft is not null;
    }

    private async void OnPrevDayClicked(object sender, RoutedEventArgs e)
    {
        await _viewModel.ShiftDayAsync(-1);
        BindState();
    }

    private async void OnNextDayClicked(object sender, RoutedEventArgs e)
    {
        await _viewModel.ShiftDayAsync(1);
        BindState();
    }

    private void OnKindFilterClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button btn && btn.Tag is string kind)
        {
            _viewModel.SelectedKindFilter = kind;
            BindState();
        }
    }

    private async void OnConfirmAndPostClicked(object sender, RoutedEventArgs e)
    {
        _viewModel.DailyUpdateEditText = DailyUpdateEditorBox.Text;
        await _viewModel.ConfirmAndPostDailyUpdateAsync();
        BindState();
    }

    private async void OnRetryRequested(object? sender, EventArgs e)
    {
        await _viewModel.LoadAsync();
        BindState();
    }
}
