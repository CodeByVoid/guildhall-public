// P08 Build workspace WinUI 3 page code-behind (WP-154):
// Live 30+ job queue sync, route labels, unified diff viewer, virtualized terminal log,
// and explicit Terminal Takeover under branch lock with refusal and audit log.

using System.Globalization;
using GuildHall.App.Services;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.Net;
using GuildHall.Core.Stores;
using GuildHall.Core.ViewModels.Workspace;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;
using Microsoft.UI.Xaml.Input;
using Windows.System;

namespace GuildHall.App.Pages.Workspace;

public sealed record BuildQueueDisplayRow(
    string JobId,
    string Title,
    string PositionAndState,
    string MetaLine,
    string RouteAndEta,
    string SelectLabel,
    string PriorityP0Label,
    Visibility PriorityVisibility,
    string CancelLabel,
    Visibility CancelVisibility,
    string RetryLabel,
    Visibility RetryVisibility);

public sealed record WorkspaceFileDisplayRow(string Path, string DisplayLabel);

public sealed record DiffLineDisplayRow(string FormattedLine);

public sealed record TakeoverAuditDisplayRow(string Line);

/// <summary>P08 Build workspace page (WP-154).</summary>
public sealed partial class BuildWorkspacePage : UserControl, IWorkspacePage
{
    private readonly AppSession _session;
    private readonly BuildWorkspaceViewModel _vm;
    private StreamSubscriptionHandle? _buildqSub;
    private StreamSubscriptionHandle? _jobSub;
    private string? _subscribedJobId;

    public BuildWorkspacePage(AppSession session, string? initialJobId = null, IWorkspaceRpcClient? rpcOverride = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        _vm = new BuildWorkspaceViewModel(
            rpcOverride ?? WorkspaceRpcFactory.Create(session),
            session.HubStatus,
            initialJobId: initialJobId);
        _vm.CurrentMember = session.CurrentMember;

        InitializeComponent();

        _vm.PropertyChanged += (_, _) => DispatcherQueue.TryEnqueue(RefreshLocalization);
        _session.HubStatus.PropertyChanged += (_, _) => DispatcherQueue.TryEnqueue(RefreshLocalization);
        Loaded += async (_, _) => await OnNavigatedToAsync(null);
        Unloaded += async (_, _) => await OnNavigatedFromAsync();
        RefreshLocalization();
    }

    public BuildWorkspaceViewModel ViewModel => _vm;

    public async Task OnNavigatedToAsync(DeepLinkRoute? route)
    {
        _vm.CurrentMember = _session.CurrentMember;
        if (!string.IsNullOrEmpty(route?.TargetId))
        {
            _vm.SelectedJobId = route.TargetId;
        }

        if (_session.StreamClient is not null)
        {
            _session.StreamClient.FrameReceived -= OnStreamFrameReceived;
            _session.StreamClient.FrameReceived += OnStreamFrameReceived;
            _buildqSub ??= await _session.StreamClient.AcquireSubscriptionAsync("buildq", 0);
        }

        await _vm.LoadWorkspaceAsync();
        await SyncSelectedJobSubscriptionAsync();
        DispatcherQueue.TryEnqueue(RefreshLocalization);
    }

    public async Task OnNavigatedFromAsync()
    {
        if (_session.StreamClient is not null)
        {
            _session.StreamClient.FrameReceived -= OnStreamFrameReceived;
        }

        if (_jobSub is not null)
        {
            await _jobSub.DisposeAsync();
            _jobSub = null;
            _subscribedJobId = null;
        }

        if (_buildqSub is not null)
        {
            await _buildqSub.DisposeAsync();
            _buildqSub = null;
        }
    }

    private async Task SyncSelectedJobSubscriptionAsync()
    {
        if (_session.StreamClient is null) return;
        var targetId = _vm.SelectedJob?.Id;
        if (string.Equals(_subscribedJobId, targetId, StringComparison.Ordinal)) return;

        if (_jobSub is not null)
        {
            await _jobSub.DisposeAsync();
            _jobSub = null;
            _subscribedJobId = null;
        }

        if (!string.IsNullOrEmpty(targetId))
        {
            _jobSub = await _session.StreamClient.AcquireSubscriptionAsync($"job:{targetId}", 0);
            _subscribedJobId = targetId;
        }
    }

    public void RefreshLocalization()
    {
        var locale = _session.Locale;

        TitleText.Text = WorkspaceL10n.Format(locale, "page.p08.title");
        ModeSplitButton.Content = WorkspaceL10n.Format(locale, "win.builds.workspace.mode.split");
        ModeDiffButton.Content = WorkspaceL10n.Format(locale, "win.builds.workspace.mode.diff");
        ModeTerminalButton.Content = WorkspaceL10n.Format(locale, "win.builds.workspace.mode.terminal");
        RefreshButton.Content = WorkspaceL10n.Format(locale, "common.refresh");

        // Center pane split / diff / terminal layout mode
        DiffPaneBorder.Visibility = _vm.CenterMode != BuildWorkspaceCenterMode.TerminalOnly ? Visibility.Visible : Visibility.Collapsed;
        TerminalPaneBorder.Visibility = _vm.CenterMode != BuildWorkspaceCenterMode.DiffOnly ? Visibility.Visible : Visibility.Collapsed;
        DiffRowDef.Height = _vm.CenterMode == BuildWorkspaceCenterMode.TerminalOnly ? new GridLength(0) : new GridLength(1, GridUnitType.Star);
        TerminalRowDef.Height = _vm.CenterMode == BuildWorkspaceCenterMode.DiffOnly ? new GridLength(0) : new GridLength(1, GridUnitType.Star);

        // Queue pause/resume control (admin)
        PauseResumeQueueButton.Visibility = _vm.CanPauseResumeQueue ? Visibility.Visible : Visibility.Collapsed;
        PauseResumeQueueButton.Content = _vm.IsQueuePaused
            ? WorkspaceL10n.Format(locale, "win.builds.workspace.resumeQueue")
            : WorkspaceL10n.Format(locale, "win.builds.workspace.pauseQueue");
        QueuePausedChip.Visibility = _vm.IsQueuePaused ? Visibility.Visible : Visibility.Collapsed;
        QueuePausedChip.Label = WorkspaceL10n.Format(locale, "win.builds.workspace.pauseQueue");

        // Dynamic V6 window banner
        var banner = _vm.GetWindowBanner(locale);
        if (banner is not null)
        {
            WindowBannerBorder.Visibility = Visibility.Visible;
            WindowHeadlineText.Text = banner.HeadlineText;
            WindowRangeChip.Label = banner.ScheduleRangeText ?? banner.StartTime;
            if (!string.IsNullOrEmpty(banner.CountdownBadgeText))
            {
                WindowCountdownChip.Label = banner.CountdownBadgeText;
                WindowCountdownChip.Visibility = Visibility.Visible;
            }
            else
            {
                WindowCountdownChip.Visibility = Visibility.Collapsed;
            }
        }
        else
        {
            WindowBannerBorder.Visibility = Visibility.Collapsed;
        }

        if (!string.IsNullOrEmpty(_vm.ErrorMessage))
        {
            ErrorBannerText.Text = _vm.ErrorMessage;
            ErrorBannerBorder.Visibility = Visibility.Visible;
        }
        else
        {
            ErrorBannerBorder.Visibility = Visibility.Collapsed;
        }

        // Live queue rows (30+ jobs)
        QueueHeadingText.Text = WorkspaceL10n.Format(locale, "build.workspace.queue");
        var liveRows = _vm.GetLiveQueueRows(locale);
        QueueCountChip.Label = WorkspaceL10n.Format(locale, "win.builds.workspace.queueSynced", ("count", liveRows.Count));

        var selectLabel = WorkspaceL10n.Format(locale, "common.open");
        var p0Label = WorkspaceL10n.Format(locale, "win.builds.workspace.priority.p0");
        var cancelLabel = WorkspaceL10n.Format(locale, "build.workspace.cancelJob");
        var retryLabel = WorkspaceL10n.Format(locale, "win.builds.runDetail.retryJob");

        var displayQueue = liveRows.Select(r =>
        {
            var posState = string.IsNullOrEmpty(r.PositionBadge) ? r.StateLabel : $"{r.PositionBadge} · {r.StateLabel}";
            var metaParts = new[] { r.ProjectName, r.ThreadDisplayLabel, r.PriorityLabel, r.WindowWaitText, r.ManualWindowAttribution }
                .Where(static s => !string.IsNullOrWhiteSpace(s));
            var routeEta = string.IsNullOrEmpty(r.EtaText) ? r.RouteLabel : $"{r.RouteLabel} · {r.EtaText}";
            return new BuildQueueDisplayRow(
                JobId: r.Id,
                Title: r.Title,
                PositionAndState: posState,
                MetaLine: string.Join(" · ", metaParts),
                RouteAndEta: routeEta,
                SelectLabel: selectLabel,
                PriorityP0Label: p0Label,
                PriorityVisibility: r.CanAdjustPriority ? Visibility.Visible : Visibility.Collapsed,
                CancelLabel: cancelLabel,
                CancelVisibility: r.CanCancel ? Visibility.Visible : Visibility.Collapsed,
                RetryLabel: retryLabel,
                RetryVisibility: r.CanRetry ? Visibility.Visible : Visibility.Collapsed);
        }).ToArray();

        QueueRepeater.ItemsSource = displayQueue;
        QueueEmptyText.Text = WorkspaceL10n.Format(locale, "win.home.myJobs.empty");
        QueueEmptyText.Visibility = displayQueue.Length == 0 ? Visibility.Visible : Visibility.Collapsed;

        // Files & unified diff
        FileFilterBox.PlaceholderText = WorkspaceL10n.Format(locale, "common.search");
        FilesRepeater.ItemsSource = _vm.FilteredFiles
            .Select(f => new WorkspaceFileDisplayRow(f.Path, $"[{f.BadgeLetter}] {f.Path} (+{f.Additions}/-{f.Deletions})"))
            .ToArray();

        var diff = _vm.SelectedFileDiff;
        SelectedDiffHeaderText.Text = diff is not null
            ? $"{diff.Path} (+{diff.Additions} / -{diff.Deletions})"
            : WorkspaceL10n.Format(locale, "win.thread.inspector.files");
        DiffLinesRepeater.ItemsSource = diff is not null
            ? diff.Lines.Select(l =>
            {
                var oldCol = l.OldLineNumber.HasValue ? l.OldLineNumber.Value.ToString(CultureInfo.InvariantCulture).PadLeft(4) : "    ";
                var newCol = l.NewLineNumber.HasValue ? l.NewLineNumber.Value.ToString(CultureInfo.InvariantCulture).PadLeft(4) : "    ";
                return new DiffLineDisplayRow($"{oldCol} {newCol} | {l.Text}");
            }).ToArray()
            : Array.Empty<DiffLineDisplayRow>();

        // Terminal & branch-lock takeover
        TerminalHeadingText.Text = WorkspaceL10n.Format(locale, "win.thread.log.title", ("lines", _vm.TerminalLog.Count));
        AcquireTakeoverButton.Content = WorkspaceL10n.Format(locale, "build.workspace.terminalTakeover");
        ReleaseTakeoverButton.Content = WorkspaceL10n.Format(locale, "win.builds.workspace.takeover.release");
        TakeoverCommandBox.PlaceholderText = WorkspaceL10n.Format(locale, "win.builds.workspace.takeover.commandPlaceholder");
        RunTakeoverCommandButton.Content = WorkspaceL10n.Format(locale, "win.builds.workspace.takeover.run");

        if (_vm.ActiveTakeoverLease is { } lease)
        {
            LockStatusChip.Label = WorkspaceL10n.Format(
                locale,
                "win.builds.workspace.takeover.activeBadge",
                ("fence", lease.FencingToken),
                ("actor", lease.DeveloperName));
            LockStatusChip.Tone = StatusChipTone.Success;
            AcquireTakeoverButton.Visibility = Visibility.Collapsed;
            ReleaseTakeoverButton.Visibility = Visibility.Visible;
            TakeoverCommandBox.IsEnabled = !_vm.IsExecutingTakeover;
            RunTakeoverCommandButton.IsEnabled = !_vm.IsExecutingTakeover;
        }
        else
        {
            var holder = _vm.CurrentResourceLock;
            LockStatusChip.Label = holder is not null
                ? $"{holder.Resource} · {holder.HolderMemberName}"
                : _vm.LockResource;
            LockStatusChip.Tone = holder is not null ? StatusChipTone.Warning : StatusChipTone.Neutral;
            AcquireTakeoverButton.Visibility = Visibility.Visible;
            AcquireTakeoverButton.IsEnabled = !_vm.IsExecutingTakeover;
            ReleaseTakeoverButton.Visibility = Visibility.Collapsed;
            TakeoverCommandBox.IsEnabled = false;
            RunTakeoverCommandButton.IsEnabled = false;
        }

        if (!string.IsNullOrEmpty(_vm.TakeoverErrorMessage))
        {
            TakeoverErrorText.Text = _vm.TakeoverErrorMessage;
            TakeoverErrorBorder.Visibility = Visibility.Visible;
        }
        else
        {
            TakeoverErrorBorder.Visibility = Visibility.Collapsed;
        }

        TerminalLogRepeater.ItemsSource = _vm.TerminalLog.SnapshotLines()
            .Select(static (line, idx) => new LogLineDisplayRow(idx + 1, line))
            .ToArray();

        TakeoverAuditHeadingText.Text = WorkspaceL10n.Format(
            locale,
            "win.builds.workspace.takeover.auditHeading",
            ("count", _vm.TakeoverAuditEntries.Length));
        TakeoverAuditRepeater.ItemsSource = _vm.TakeoverAuditEntries
            .Select(static a => new TakeoverAuditDisplayRow($"[fence #{a.FencingToken}] {a.ActorName}: $ {a.Command} (exit {a.ExitCode})"))
            .ToArray();
    }

    private void OnStreamFrameReceived(object? sender, ServerFrame frame)
    {
        _vm.ApplyServerFrame(frame);
        DispatcherQueue.TryEnqueue(RefreshLocalization);
    }

    private void OnModeSplitClicked(object sender, RoutedEventArgs e) { _vm.CenterMode = BuildWorkspaceCenterMode.Split; RefreshLocalization(); }
    private void OnModeDiffClicked(object sender, RoutedEventArgs e) { _vm.CenterMode = BuildWorkspaceCenterMode.DiffOnly; RefreshLocalization(); }
    private void OnModeTerminalClicked(object sender, RoutedEventArgs e) { _vm.CenterMode = BuildWorkspaceCenterMode.TerminalOnly; RefreshLocalization(); }

    private async void OnPauseResumeQueueClicked(object sender, RoutedEventArgs e)
    {
        if (_vm.IsQueuePaused)
        {
            await _vm.ResumeQueueAsync();
        }
        else
        {
            await _vm.PauseQueueAsync("paused_from_windows_workspace");
        }
    }

    private async void OnRefreshClicked(object sender, RoutedEventArgs e) => await _vm.LoadWorkspaceAsync();

    private async void OnSelectJobClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string jobId } && !string.IsNullOrEmpty(jobId))
        {
            _vm.SelectedJobId = jobId;
            await SyncSelectedJobSubscriptionAsync();
            await _vm.LoadWorkspaceAsync();
        }
    }

    private async void OnPromoteJobP0Clicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string jobId } && !string.IsNullOrEmpty(jobId))
        {
            await _vm.SetPriorityAsync(jobId, JobPriority.P0);
        }
    }

    private async void OnCancelQueueJobClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string jobId } && !string.IsNullOrEmpty(jobId))
        {
            await _vm.CancelJobAsync(jobId);
        }
    }

    private async void OnRetryQueueJobClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string jobId } && !string.IsNullOrEmpty(jobId))
        {
            await _vm.RetryJobAsync(jobId);
        }
    }

    private void OnFileFilterChanged(object sender, TextChangedEventArgs e)
    {
        _vm.FileFilterQuery = FileFilterBox.Text;
        RefreshLocalization();
    }

    private void OnSelectFileClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string path } && !string.IsNullOrEmpty(path))
        {
            _vm.SelectedFilePath = path;
            RefreshLocalization();
        }
    }

    private async void OnAcquireTakeoverClicked(object sender, RoutedEventArgs e)
    {
        await _vm.RequestTakeoverAsync(_session.Locale);
        RefreshLocalization();
    }

    private async void OnReleaseTakeoverClicked(object sender, RoutedEventArgs e)
    {
        await _vm.ReleaseTakeoverAsync();
        RefreshLocalization();
    }

    private async void OnRunTakeoverCommandClicked(object sender, RoutedEventArgs e)
    {
        await ExecuteTakeoverCommandFromBoxAsync();
    }

    private async void OnTakeoverCommandKeyDown(object sender, KeyRoutedEventArgs e)
    {
        if (e.Key == VirtualKey.Enter)
        {
            e.Handled = true;
            await ExecuteTakeoverCommandFromBoxAsync();
        }
    }

    private async Task ExecuteTakeoverCommandFromBoxAsync()
    {
        _vm.TakeoverCommandInput = TakeoverCommandBox.Text;
        var res = await _vm.SendTakeoverCommandAsync(locale: _session.Locale);
        if (res is not null)
        {
            TakeoverCommandBox.Text = string.Empty;
        }

        RefreshLocalization();
    }
}
