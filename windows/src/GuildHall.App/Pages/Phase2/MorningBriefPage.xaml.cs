// P23 Morning Brief WinUI 3 code-behind (WP-221).

using GuildHall.App.Services;
using GuildHall.Core.ViewModels.Admin;
using GuildHall.Core.ViewModels.Phase2;
using GuildHall.Design.Controls;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace GuildHall.App.Pages.Phase2;

/// <summary>Display item for a parsed Markdown section of the morning brief.</summary>
public sealed record BriefSectionDisplayItem(string Heading, string BodyText);

/// <summary>P23 Morning Brief page with date navigation, Markdown sections, and missed-brief Run now.</summary>
public sealed partial class MorningBriefPage : UserControl
{
    private readonly AppSession _session;
    private readonly MorningBriefViewModel _viewModel;

    public MorningBriefPage(AppSession session, string? initialDate = null, MorningBriefViewModel? viewModel = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        IMorningBriefServiceClient svc = session.RpcClient is not null
            ? new RpcMorningBriefServiceClient(session.RpcClient)
            : new FakeMorningBriefServiceClient(initialDate);
        _viewModel = viewModel ?? new MorningBriefViewModel(svc, initialDate);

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
        PageTitleText.Text = AdminL10n.Get(locale, "win.p23.title");
        RunNowButton.Content = AdminL10n.Get(locale, "win.admin.runNow");
        MissedTitleText.Text = AdminL10n.Get(locale, "win.p23.missedTitle");
        BindState();
    }

    private void BindState()
    {
        var locale = _session.Locale;
        DateSubtitleText.Text = _viewModel.SelectedDate;
        RunNowButton.Visibility = _viewModel.CanRunNow ? Visibility.Visible : Visibility.Collapsed;
        RunNowButton.IsEnabled = !_viewModel.IsGeneratingNow;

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

        if (_viewModel.Brief is null)
        {
            PageStateHost.State = FourStateMode.Empty;
            PageStateHost.EmptyTitle = AdminL10n.Get(locale, "win.p23.empty", ("date", _viewModel.SelectedDate));
            MissedBanner.Visibility = Visibility.Collapsed;
            BriefSectionsList.ItemsSource = Array.Empty<BriefSectionDisplayItem>();
            return;
        }

        PageStateHost.State = FourStateMode.Content;
        MissedBanner.Visibility = _viewModel.Brief.IsMissed ? Visibility.Visible : Visibility.Collapsed;
        MissedBodyText.Text = _viewModel.Brief.BodyMarkdown;

        var sections = _viewModel.Brief.ParseSections()
            .Select(s => new BriefSectionDisplayItem(s.Heading, string.Join("\n", s.BodyLines)))
            .ToArray();
        BriefSectionsList.ItemsSource = sections;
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

    private async void OnRunNowClicked(object sender, RoutedEventArgs e)
    {
        await _viewModel.RunNowAsync();
        BindState();
    }

    private async void OnRetryRequested(object? sender, EventArgs e)
    {
        await _viewModel.LoadAsync();
        BindState();
    }
}
