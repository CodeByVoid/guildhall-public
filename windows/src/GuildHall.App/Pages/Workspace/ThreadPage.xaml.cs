// P05 Thread WinUI 3 page code-behind (WP-153):
// Virtualized ItemsRepeater timeline with x:Bind, coalesced streaming updates,
// shared message queue Edit/Withdraw/Steer/Stop, merge_same_sender display,
// 8 GB lean memory/pressure banners, dynamic heavy-job wait banner,
// virtualized log surface, artifact chips, and D2 private indicator.

using GuildHall.App.Services;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.Net;
using GuildHall.Core.Stores;
using GuildHall.Core.ViewModels.Workspace;
using Microsoft.UI.Input;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;
using Microsoft.UI.Xaml.Input;
using Windows.System;
using Windows.UI.Core;

namespace GuildHall.App.Pages.Workspace;

public sealed record ThreadTimelineDisplayRow(
    string Id,
    string SenderLabel,
    string TimestampLabel,
    string BodyText,
    string StatusLabel,
    string SecondaryMeta,
    Visibility SecondaryMetaVisibility,
    string JobId,
    string SignOffRequestId,
    string SignOffActionLabel,
    string DeclineActionLabel,
    string CancelJobLabel,
    Visibility SignOffVisibility,
    Visibility CancelJobVisibility,
    Visibility ActionsVisibility);

public sealed record ThreadQueuedDisplayRow(
    string MessageId,
    string Text,
    string MetaLine,
    string EditLabel,
    string WithdrawLabel);

public sealed record ThreadSideEffectRow(
    string Id,
    string Summary,
    string Target,
    string DoneLabel,
    string RunAgainLabel,
    string DiscardLabel);

public sealed record LogLineDisplayRow(int LineNumber, string Line);

public sealed record ArtifactDisplayRow(string Name, string Label);

/// <summary>P05 live shared session page (WP-153).</summary>
public sealed partial class ThreadPage : UserControl, IWorkspacePage
{
    private readonly AppSession _session;
    private readonly ThreadViewModel _vm;
    private StreamSubscriptionHandle? _threadSub;
    private bool _suppressComposerChange;

    public ThreadPage(AppSession session, string threadId, IWorkspaceRpcClient? rpcOverride = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        _vm = new ThreadViewModel(
            threadId,
            rpcOverride ?? WorkspaceRpcFactory.Create(session),
            session.HubStatus,
            session.CacheStore,
            session.OutboxStore);
        _vm.CurrentMember = session.CurrentMember;
        _vm.Locale = session.Locale;

        InitializeComponent();

        _vm.PropertyChanged += (_, _) => DispatcherQueue.TryEnqueue(RefreshLocalization);
        _session.HubStatus.PropertyChanged += (_, _) => DispatcherQueue.TryEnqueue(RefreshLocalization);
        Loaded += async (_, _) => await OnNavigatedToAsync(null);
        Unloaded += async (_, _) => await OnNavigatedFromAsync();

        RefreshLocalization();
    }

    public ThreadViewModel ViewModel => _vm;

    public async Task OnNavigatedToAsync(DeepLinkRoute? route)
    {
        _vm.CurrentMember = _session.CurrentMember;
        _vm.Locale = _session.Locale;
        if (route?.Seq is long targetSeq)
        {
            _vm.HighlightedSeq = targetSeq;
        }

        if (_session.StreamClient is not null)
        {
            _session.StreamClient.FrameReceived -= OnStreamFrameReceived;
            _session.StreamClient.FrameReceived += OnStreamFrameReceived;
            _threadSub ??= await _session.StreamClient.AcquireSubscriptionAsync($"thread:{_vm.ThreadId}", 0);
        }

        await _vm.LoadAsync();
        DispatcherQueue.TryEnqueue(RefreshLocalization);
    }

    public async Task OnNavigatedFromAsync()
    {
        if (_session.StreamClient is not null)
        {
            _session.StreamClient.FrameReceived -= OnStreamFrameReceived;
        }

        if (_threadSub is not null)
        {
            await _threadSub.DisposeAsync();
            _threadSub = null;
        }

        _vm.Dispose();
    }

    public void RefreshLocalization()
    {
        var locale = _session.Locale;
        if (_vm.Locale != locale)
        {
            _vm.Locale = locale;
        }

        var thr = _vm.ThreadState.Thread;
        ThreadTitleText.Text = !string.IsNullOrWhiteSpace(thr?.Title)
            ? thr.Title
            : WorkspaceL10n.Format(locale, "page.p05.title");
        ThreadMetaText.Text = thr is not null
            ? $"{thr.Id} · {thr.Status}" + (string.IsNullOrEmpty(thr.Branch) ? string.Empty : $" · {thr.Branch}")
            : _vm.ThreadId;

        // D2 Private Indicator
        if (_vm.IsPrivateThread)
        {
            VisibilityChip.Label = WorkspaceL10n.Format(locale, "win.thread.privateBadge");
            VisibilityChip.Tone = StatusChipTone.Brand;
            VisibilityChip.IconKey = "GhIconLockPath";
            PrivateIndicatorBanner.Visibility = Visibility.Visible;
            PrivateIndicatorText.Text = WorkspaceL10n.Format(locale, "thread.visibility.privateNote");
        }
        else
        {
            VisibilityChip.Label = WorkspaceL10n.Format(locale, "win.thread.sharedBadge");
            VisibilityChip.Tone = StatusChipTone.Neutral;
            VisibilityChip.IconKey = "GhIconThreadPath";
            PrivateIndicatorBanner.Visibility = Visibility.Collapsed;
        }

        // Neutral 8 GB baseline profile chip
        var (profLabel, profTone) = _vm.GetProfileChip(locale);
        ProfileChip.Label = profLabel;
        ProfileChip.Tone = profTone;

        MarkDoneButton.Content = WorkspaceL10n.Format(locale, "win.thread.action.markDone");
        ToggleInspectorButton.Content = WorkspaceL10n.Format(locale, "win.thread.inspector.liveRun");

        // 8 GB lean memory/pressure banner
        var (memVisible, memTitle, memBody, _) = _vm.GetMemoryPressureBanner(locale);
        MemoryPressureBanner.Visibility = memVisible ? Visibility.Visible : Visibility.Collapsed;
        MemoryPressureTitleText.Text = memTitle;
        MemoryPressureBodyText.Text = memBody;

        // Dynamic heavy-job / exclusive-window wait banner
        var windowWait = _vm.GetHeavyWindowWaitBanner(locale);
        if (!string.IsNullOrEmpty(windowWait))
        {
            HeavyWindowBannerText.Text = windowWait;
            HeavyWindowBanner.Visibility = Visibility.Visible;
        }
        else
        {
            HeavyWindowBanner.Visibility = Visibility.Collapsed;
        }

        // node_required banner
        NodeRequiredBanner.Visibility = _vm.HasNodeRequiredJob ? Visibility.Visible : Visibility.Collapsed;
        NodeRequiredText.Text = WorkspaceL10n.Format(locale, "win.thread.nodeRequired.banner");
        AskAdminButton.Content = WorkspaceL10n.Format(locale, "win.thread.nodeRequired.askAdmin");

        // Interrupted turn & uncertain side effects
        InterruptedBanner.Visibility = _vm.IsInterrupted ? Visibility.Visible : Visibility.Collapsed;
        InterruptedTitleText.Text = WorkspaceL10n.Format(locale, "win.thread.interrupted.title");
        InterruptedBodyText.Text = WorkspaceL10n.Format(locale, "win.thread.interrupted.body");
        ContinueNoteBox.PlaceholderText = WorkspaceL10n.Format(locale, "win.thread.interrupted.notePlaceholder");
        ContinueTurnButton.Content = WorkspaceL10n.Format(locale, "win.thread.interrupted.continue");
        RestartTurnButton.Content = WorkspaceL10n.Format(locale, "win.thread.interrupted.restart");
        UncertainSideEffectsRepeater.ItemsSource = _vm.InterruptedSummary.UncertainItems.Select(se => new ThreadSideEffectRow(
            se.Id,
            se.Kind,
            se.Target,
            WorkspaceL10n.Format(locale, "win.thread.sideEffect.checkedDone"),
            WorkspaceL10n.Format(locale, "win.thread.sideEffect.runAgain"),
            WorkspaceL10n.Format(locale, "win.thread.sideEffect.discard"))).ToArray();

        // Catch-up card
        if (_vm.ThreadState.CatchUp is { } catchUp && !string.IsNullOrWhiteSpace(catchUp.Text))
        {
            CatchUpTitleText.Text = WorkspaceL10n.Format(locale, "win.thread.catchUp.title");
            CatchUpBodyText.Text = catchUp.Text;
            CatchUpCardBorder.Visibility = Visibility.Visible;
        }
        else
        {
            CatchUpCardBorder.Visibility = Visibility.Collapsed;
        }

        // Virtualized ItemsRepeater Timeline
        var signOffLabel = WorkspaceL10n.Format(locale, "thread.signoff.action");
        var declineLabel = WorkspaceL10n.Format(locale, "thread.signoff.decline");
        var cancelJobLabel = WorkspaceL10n.Format(locale, "build.workspace.cancelJob");
        TimelineRepeater.ItemsSource = _vm.TimelineItems.Select(item =>
        {
            var isSignOff = item.Kind == ThreadTimelineItemKind.ReleaseSignOff && !string.IsNullOrEmpty(item.SignOffRequestId);
            var isCancelableJob = item.Kind == ThreadTimelineItemKind.BuildJobCard && item.CanCancelJob && !string.IsNullOrEmpty(item.JobId);
            return new ThreadTimelineDisplayRow(
                item.Id,
                item.SenderLabel,
                item.TimestampLabel,
                item.BodyText,
                item.StatusLabel,
                item.SecondaryMeta ?? string.Empty,
                string.IsNullOrEmpty(item.SecondaryMeta) ? Visibility.Collapsed : Visibility.Visible,
                item.JobId ?? string.Empty,
                item.SignOffRequestId ?? string.Empty,
                signOffLabel,
                declineLabel,
                cancelJobLabel,
                isSignOff ? Visibility.Visible : Visibility.Collapsed,
                isCancelableJob ? Visibility.Visible : Visibility.Collapsed,
                (isSignOff || isCancelableJob) ? Visibility.Visible : Visibility.Collapsed);
        }).ToArray();

        // Shared Message Queue & merge_same_sender display
        var queuedRows = _vm.QueuedRows;
        QueuedPanelBorder.Visibility = queuedRows.Count > 0 ? Visibility.Visible : Visibility.Collapsed;
        QueuedHeadingText.Text = WorkspaceL10n.Format(locale, "win.thread.queue.heading", ("count", queuedRows.Count));
        MergeSameSenderStatusText.Text = WorkspaceL10n.Format(
            locale,
            _vm.MergeSameSenderEnabled ? "win.thread.queue.mergeActive" : "win.thread.queue.mergeOff");

        var editLabel = WorkspaceL10n.Format(locale, "win.thread.queue.edit");
        var withdrawLabel = WorkspaceL10n.Format(locale, "win.thread.queue.withdraw");
        QueuedMessagesRepeater.ItemsSource = queuedRows.Select(q =>
        {
            var meta = q.MergeGroupSize > 1
                ? $"{q.SenderId} · {WorkspaceL10n.Format(locale, "win.thread.queue.mergedBadge", ("count", q.MergeGroupSize))}"
                : q.SenderId;
            return new ThreadQueuedDisplayRow(q.MessageId, q.Text, meta, editLabel, withdrawLabel);
        }).ToArray();

        if (!string.IsNullOrEmpty(_vm.EditingQueuedMessageId))
        {
            QueuedEditBar.Visibility = Visibility.Visible;
            if (QueuedEditTextBox.Text != _vm.EditingQueuedMessageText)
            {
                QueuedEditTextBox.Text = _vm.EditingQueuedMessageText;
            }

            SaveQueuedEditButton.Content = WorkspaceL10n.Format(locale, "win.thread.queue.saveEdit");
            CancelQueuedEditButton.Content = WorkspaceL10n.Format(locale, "common.cancel");
        }
        else
        {
            QueuedEditBar.Visibility = Visibility.Collapsed;
        }

        // Composer
        ModeQueueButton.Content = WorkspaceL10n.Format(locale, "win.thread.composer.queueMode");
        ModeSteerButton.Content = WorkspaceL10n.Format(locale, "win.thread.composer.steerMode");
        StopTurnButton.Content = WorkspaceL10n.Format(locale, "thread.composer.stop");
        StopTurnButton.Visibility = _vm.IsRunningTurn ? Visibility.Visible : Visibility.Collapsed;
        SendButton.Content = _vm.ComposerMode == ThreadComposerMode.Steer
            ? WorkspaceL10n.Format(locale, "thread.composer.steer")
            : WorkspaceL10n.Format(locale, "thread.composer.send");
        ComposerInputBox.PlaceholderText = WorkspaceL10n.Format(locale, "thread.composer.placeholder");
        ComposerHintText.Text = _vm.IsOffline
            ? WorkspaceL10n.Format(locale, "win.thread.composer.offlineQueue")
            : (_vm.IsDraftSaved
                ? WorkspaceL10n.Format(locale, "win.thread.composer.draftSaved")
                : WorkspaceL10n.Format(locale, "win.thread.composer.shortcutHint"));

        if (ComposerInputBox.Text != _vm.ComposerText)
        {
            _suppressComposerChange = true;
            ComposerInputBox.Text = _vm.ComposerText;
            _suppressComposerChange = false;
        }

        // Right Inspector + Virtualized Log Surface + Artifact Chips
        InspectorBorder.Visibility = _vm.IsInspectorVisible ? Visibility.Visible : Visibility.Collapsed;
        TabLiveRunButton.Content = WorkspaceL10n.Format(locale, "win.thread.inspector.liveRun");
        TabFilesButton.Content = WorkspaceL10n.Format(locale, "win.thread.inspector.files");
        TabBuildsButton.Content = WorkspaceL10n.Format(locale, "win.thread.inspector.builds");
        InspectorSummaryText.Text = BuildInspectorSummary();

        var logLines = _vm.LogBuffer.SnapshotLines();
        LogHeaderText.Text = WorkspaceL10n.Format(locale, "win.thread.log.title", ("lines", logLines.Count));
        LogLinesRepeater.ItemsSource = logLines.Select((line, idx) => new LogLineDisplayRow(idx + 1, line)).ToArray();

        ArtifactsHeadingText.Text = WorkspaceL10n.Format(locale, "win.thread.artifacts.title");
        ArtifactsRepeater.ItemsSource = _vm.Artifacts
            .Select(a => new ArtifactDisplayRow(a.Name, $"{a.Name} ({a.FormattedSize})"))
            .ToArray();
    }

    private string BuildInspectorSummary() => _vm.SelectedInspectorTab switch
    {
        ThreadInspectorTab.Files => $"{_vm.ThreadState.FilesChanged.Length} changed file(s)",
        ThreadInspectorTab.TestsAndBuilds => $"{_vm.ThreadState.Jobs.Length} build job(s)",
        _ => _vm.ThreadState.RunningTurn is { } rt
            ? $"{rt.Backend} · {rt.Model} · {rt.TokensIn} in / {rt.TokensOut} out"
            : $"{_vm.ThreadState.Locks.Length} lock(s) · {_vm.ThreadState.Decisions.Length} decision(s)",
    };

    private void OnStreamFrameReceived(object? sender, ServerFrame frame)
        => _vm.IngestStreamFrame(frame);

    private void OnComposerTextChanged(object sender, TextChangedEventArgs e)
    {
        if (_suppressComposerChange) return;
        _vm.ComposerText = ComposerInputBox.Text;
    }

    private async void OnComposerKeyDown(object sender, KeyRoutedEventArgs e)
    {
        var ctrlState = InputKeyboardSource.GetKeyStateForCurrentThread(VirtualKey.Control);
        if (e.Key == VirtualKey.Enter && ctrlState.HasFlag(CoreVirtualKeyStates.Down))
        {
            e.Handled = true;
            await _vm.SendComposerMessageAsync();
        }
    }

    private async void OnSendClicked(object sender, RoutedEventArgs e) => await _vm.SendComposerMessageAsync();
    private void OnModeQueueClicked(object sender, RoutedEventArgs e) { _vm.ComposerMode = ThreadComposerMode.Queue; RefreshLocalization(); }
    private void OnModeSteerClicked(object sender, RoutedEventArgs e) { _vm.ComposerMode = ThreadComposerMode.Steer; RefreshLocalization(); }
    private async void OnStopTurnClicked(object sender, RoutedEventArgs e) => await _vm.StopRunningTurnAsync();

    private void OnEditQueuedClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string id })
        {
            _vm.BeginEditQueuedMessage(id);
            RefreshLocalization();
        }
    }

    private async void OnSaveQueuedEditClicked(object sender, RoutedEventArgs e)
    {
        _vm.EditingQueuedMessageText = QueuedEditTextBox.Text;
        await _vm.SaveEditedQueuedMessageAsync();
    }

    private void OnCancelQueuedEditClicked(object sender, RoutedEventArgs e)
    {
        _vm.EditingQueuedMessageId = null;
        _vm.EditingQueuedMessageText = string.Empty;
        RefreshLocalization();
    }

    private async void OnWithdrawQueuedClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string id })
        {
            await _vm.WithdrawQueuedMessageAsync(id);
        }
    }

    private async void OnContinueInterruptedClicked(object sender, RoutedEventArgs e)
    {
        _vm.ContinueNoteText = ContinueNoteBox.Text;
        await _vm.ContinueInterruptedAsync();
    }

    private async void OnRestartInterruptedClicked(object sender, RoutedEventArgs e) => await _vm.RestartInterruptedAsync();

    private async void OnSideEffectDoneClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string id }) await _vm.ResolveSideEffectAsync(id, SideEffectAction.CheckedDone);
    }

    private async void OnSideEffectRunAgainClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string id }) await _vm.ResolveSideEffectAsync(id, SideEffectAction.RunAgain);
    }

    private async void OnSideEffectDiscardClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string id }) await _vm.ResolveSideEffectAsync(id, SideEffectAction.Discard);
    }

    private async void OnSignOffReleaseClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string id }) await _vm.SignOffReleaseAsync(id, SignOffDecision.SignOff);
    }

    private async void OnDeclineReleaseClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string id }) await _vm.SignOffReleaseAsync(id, SignOffDecision.Decline);
    }

    private async void OnCancelThreadJobClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string id }) await _vm.CancelThreadJobAsync(id);
    }

    private async void OnMarkDoneClicked(object sender, RoutedEventArgs e) => await _vm.MarkDoneAsync();
    private void OnToggleInspectorClicked(object sender, RoutedEventArgs e) { _vm.IsInspectorVisible = !_vm.IsInspectorVisible; RefreshLocalization(); }
    private void OnAskAdminClicked(object sender, RoutedEventArgs e) => _session.RouteDeepLink(DeepLinkRoute.AdminHub("queue"));

    private void OnTabLiveRunClicked(object sender, RoutedEventArgs e) { _vm.SelectedInspectorTab = ThreadInspectorTab.LiveRun; RefreshLocalization(); }
    private void OnTabFilesClicked(object sender, RoutedEventArgs e) { _vm.SelectedInspectorTab = ThreadInspectorTab.Files; RefreshLocalization(); }
    private void OnTabBuildsClicked(object sender, RoutedEventArgs e) { _vm.SelectedInspectorTab = ThreadInspectorTab.TestsAndBuilds; RefreshLocalization(); }
}
