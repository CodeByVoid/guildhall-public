// P07 Run detail WinUI 3 page code-behind (WP-154).
// Displays run summary, steps, side effects, build jobs with `cloud: <runner>` / `node: <name>` / `hub`
// ran_on labels, Windows signing badges ("Unsigned" / "Test-signed, internal only"), and read-only Feishu
// release check status + "Open in Feishu" (zero Approve button, R6).

using GuildHall.App.Services;
using GuildHall.Core.Net;
using GuildHall.Core.Stores;
using GuildHall.Core.ViewModels.Workspace;
using GuildHall.Design.Controls;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;
using Windows.System;

namespace GuildHall.App.Pages.Workspace;

public sealed record RunJobDisplayRow(
    string JobId,
    string Title,
    string MetaLine,
    string RanOnLabel,
    string StateLabel,
    Visibility SigningVisibility,
    string SignedWithLine,
    Visibility SignedWithVisibility,
    string WindowsSigningBadge,
    Visibility WindowsSigningVisibility,
    string SmartScreenNote,
    Visibility SmartScreenVisibility,
    string ArtifactsSummary,
    Visibility ArtifactsVisibility,
    Visibility FeishuBannerVisibility,
    string FeishuStatusText,
    string FeishuActionLabel,
    string FeishuUrl,
    string OpenWorkspaceLabel,
    string RetryLabel,
    Visibility RetryVisibility,
    string CancelLabel,
    Visibility CancelVisibility);

public sealed record RunStepDisplayRow(string Title, string Detail);

public sealed record RunSideEffectDisplayRow(string Summary, string MetaLine);

/// <summary>P07 Run detail workspace page (WP-154).</summary>
public sealed partial class RunDetailPage : UserControl, IWorkspacePage
{
    private readonly AppSession _session;
    private readonly RunDetailViewModel _vm;

    public RunDetailPage(AppSession session, string runId, IWorkspaceRpcClient? rpcOverride = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        _vm = new RunDetailViewModel(runId, rpcOverride ?? WorkspaceRpcFactory.Create(session), session.HubStatus);
        _vm.CurrentMember = session.CurrentMember;

        InitializeComponent();

        _vm.PropertyChanged += (_, _) => DispatcherQueue.TryEnqueue(RefreshLocalization);
        _session.HubStatus.PropertyChanged += (_, _) => DispatcherQueue.TryEnqueue(RefreshLocalization);
        Loaded += async (_, _) => await OnNavigatedToAsync(null);
        RefreshLocalization();
    }

    public RunDetailViewModel ViewModel => _vm;

    public async Task OnNavigatedToAsync(DeepLinkRoute? route)
    {
        _vm.CurrentMember = _session.CurrentMember;
        await _vm.LoadAsync();
        DispatcherQueue.TryEnqueue(RefreshLocalization);
    }

    public Task OnNavigatedFromAsync() => Task.CompletedTask;

    public void RefreshLocalization()
    {
        var locale = _session.Locale;
        var run = _vm.Run;

        TitleText.Text = run is not null && !string.IsNullOrWhiteSpace(run.Summary)
            ? run.Summary
            : WorkspaceL10n.Format(locale, "page.p07.title");
        RunMetaText.Text = run is not null
            ? $"{run.Id} · {run.Kind} · {run.State}"
            : _vm.RunId;

        BackToHistoryButton.Content = WorkspaceL10n.Format(locale, "page.p12.title");
        RefreshButton.Content = WorkspaceL10n.Format(locale, "common.refresh");

        BackendHeadingText.Text = WorkspaceL10n.Format(locale, "thread.new.backend");
        BackendValueText.Text = _vm.BackendAndModelText;
        DurationHeadingText.Text = WorkspaceL10n.Format(locale, "page.p07.title");
        DurationValueText.Text = _vm.GetDurationText(locale);
        CostHeadingText.Text = WorkspaceL10n.Format(locale, "win.projectOverview.budgetLabel");
        CostValueText.Text = _vm.CostText;
        TestsHeadingText.Text = WorkspaceL10n.Format(locale, "win.thread.inspector.builds");

        if (_vm.TestSummary is { } ts)
        {
            TestsSummaryChip.Label = WorkspaceL10n.Format(
                locale,
                "win.builds.runDetail.testSummary",
                ("passed", ts.Passed),
                ("failed", ts.Failed),
                ("skipped", ts.Skipped));
            TestsSummaryChip.Tone = ts.Failed > 0 ? StatusChipTone.Critical : StatusChipTone.Success;
        }
        else
        {
            TestsSummaryChip.Label = WorkspaceL10n.Format(locale, "common.none");
            TestsSummaryChip.Tone = StatusChipTone.Neutral;
        }

        JobsHeadingText.Text = WorkspaceL10n.Format(locale, "build.workspace.queue");
        var retryLabel = WorkspaceL10n.Format(locale, "win.builds.runDetail.retryJob");
        var cancelLabel = WorkspaceL10n.Format(locale, "win.builds.runDetail.cancelJob");
        var openWsLabel = WorkspaceL10n.Format(locale, "win.builds.runDetail.openWorkspace");

        var jobRows = _vm.GetJobRows(locale).Select(r =>
        {
            var metaParts = new[] { r.KindLabel, r.DurationText, r.ExitCodeLabel }
                .Where(static s => !string.IsNullOrWhiteSpace(s));
            var artifactsText = r.Artifacts.IsEmpty
                ? string.Empty
                : string.Join("  ·  ", r.Artifacts.Select(static a => $"{a.Name} ({a.FormattedSize})"));
            return new RunJobDisplayRow(
                JobId: r.Id,
                Title: r.Title,
                MetaLine: string.Join(" · ", metaParts),
                RanOnLabel: r.RanOnLabel,
                StateLabel: r.StateLabel,
                SigningVisibility: r.Signing.HasContent ? Visibility.Visible : Visibility.Collapsed,
                SignedWithLine: r.Signing.SignedWithLine ?? string.Empty,
                SignedWithVisibility: !string.IsNullOrEmpty(r.Signing.SignedWithLine) ? Visibility.Visible : Visibility.Collapsed,
                WindowsSigningBadge: r.Signing.WindowsProviderLabel ?? string.Empty,
                WindowsSigningVisibility: !string.IsNullOrEmpty(r.Signing.WindowsProviderLabel) ? Visibility.Visible : Visibility.Collapsed,
                SmartScreenNote: r.Signing.SmartScreenNote ?? string.Empty,
                SmartScreenVisibility: !string.IsNullOrEmpty(r.Signing.SmartScreenNote) ? Visibility.Visible : Visibility.Collapsed,
                ArtifactsSummary: artifactsText,
                ArtifactsVisibility: !string.IsNullOrEmpty(artifactsText) ? Visibility.Visible : Visibility.Collapsed,
                FeishuBannerVisibility: r.IsHeldRelease ? Visibility.Visible : Visibility.Collapsed,
                FeishuStatusText: r.FeishuStatusText ?? string.Empty,
                FeishuActionLabel: r.FeishuActionLabel ?? string.Empty,
                FeishuUrl: r.FeishuUrl ?? string.Empty,
                OpenWorkspaceLabel: openWsLabel,
                RetryLabel: retryLabel,
                RetryVisibility: r.CanRetry ? Visibility.Visible : Visibility.Collapsed,
                CancelLabel: cancelLabel,
                CancelVisibility: r.CanCancel ? Visibility.Visible : Visibility.Collapsed);
        }).ToArray();

        JobsRepeater.ItemsSource = jobRows;
        JobsEmptyText.Text = WorkspaceL10n.Format(locale, "win.home.myJobs.empty");
        JobsEmptyText.Visibility = jobRows.Length == 0 ? Visibility.Visible : Visibility.Collapsed;

        StepsHeadingText.Text = WorkspaceL10n.Format(locale, "win.thread.inspector.liveRun");
        StepsRepeater.ItemsSource = _vm.Steps
            .Select(s => new RunStepDisplayRow($"{s.Title} ({s.State})", string.IsNullOrWhiteSpace(s.Detail) ? s.Kind : s.Detail))
            .ToArray();

        SideEffectsHeadingText.Text = WorkspaceL10n.Format(locale, "win.thread.interrupted.title");
        var seRows = _vm.SideEffects
            .Select(se => new RunSideEffectDisplayRow(
                string.IsNullOrWhiteSpace(se.Result) ? se.Kind : $"{se.Kind}: {se.Result}",
                $"{se.State} · {se.Target}"))
            .ToArray();
        SideEffectsRepeater.ItemsSource = seRows;
        SideEffectsEmptyText.Text = WorkspaceL10n.Format(locale, "common.none");
        SideEffectsEmptyText.Visibility = seRows.Length == 0 ? Visibility.Visible : Visibility.Collapsed;

        RunStateHost.Locale = locale;
        if (_vm.IsLoading && run is null)
        {
            RunStateHost.State = FourStateMode.Loading;
        }
        else if (!string.IsNullOrEmpty(_vm.ErrorMessage) && run is null)
        {
            RunStateHost.ErrorMessage = _vm.ErrorMessage;
            RunStateHost.State = FourStateMode.Error;
        }
        else
        {
            RunStateHost.State = FourStateMode.Content;
        }
    }

    private void OnBackToHistoryClicked(object sender, RoutedEventArgs e)
        => _session.RouteDeepLink(DeepLinkRoute.Run(string.Empty));

    private async void OnRefreshClicked(object sender, RoutedEventArgs e) => await _vm.LoadAsync();
    private async void OnRetryRequested(object? sender, EventArgs e) => await _vm.LoadAsync();

    private void OnOpenWorkspaceClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string jobId } && !string.IsNullOrEmpty(jobId))
        {
            _session.RouteDeepLink(DeepLinkRoute.Job(jobId));
        }
    }

    private async void OnRetryJobClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string jobId } && !string.IsNullOrEmpty(jobId))
        {
            await _vm.RetryJobAsync(jobId);
        }
    }

    private async void OnCancelJobClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string jobId } && !string.IsNullOrEmpty(jobId))
        {
            await _vm.CancelJobAsync(jobId);
        }
    }

    private async void OnOpenInFeishuClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string url } && Uri.TryCreate(url, UriKind.Absolute, out var uri))
        {
            await Launcher.LaunchUriAsync(uri);
        }
    }
}
