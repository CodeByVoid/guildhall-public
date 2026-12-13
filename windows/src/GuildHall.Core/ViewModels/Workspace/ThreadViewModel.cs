// WP-153 pure cross-platform ViewModel for P05 Thread (live shared session):
// - Virtualized timeline item projection for WinUI ItemsRepeater (`x:Bind`)
// - Off-UI-thread reduction + 16 ms frame-coalesced streaming updates (`CoalesceIntervalMs`)
// - Shared message queue with Edit, Withdraw, Steer, Stop, and `turn.queue.merge_same_sender` display (R49)
// - 8 GB lean memory/pressure banners (R48), dynamic heavy-job wait banner (R13/R37 — zero hardcoded 01:00/05:00),
//   `node_required` prompt with "Ask an admin" (§4.11)
// - Virtualized append-only log line buffer (constant-cost rendering for thousands of streaming lines)
// - Artifact chips, D2 private-thread indicator, interrupted banner with side-effect resolution (never auto-replayed)
// - Offline FIFO outbox (`GuildOutboxStore`) & draft persistence (`GuildCacheStore`)
// - 6-tab right inspector state (Live run, Branch & lock, Files, Tests & builds, Work order, Feishu sync).
// Spec: Dev Plan §4.7, §8.2, §8.8, §22 WP-153 (parity with WP-142); Master Plan 7.1, 7.6, 7.9, D2, R6, R13, R48, R49, R50.

using System.Collections.Immutable;
using System.Text;
using CommunityToolkit.Mvvm.ComponentModel;
using GuildHall.Core.Core;
using GuildHall.Core.Data;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.L10n;
using GuildHall.Core.State.Reducers;
using GuildHall.Core.Stores;
using ThreadState = GuildHall.Core.State.Reducers.ThreadState;

namespace GuildHall.Core.ViewModels.Workspace;

public enum ThreadComposerMode
{
    Queue,
    Steer,
}

public enum ThreadInspectorTab
{
    LiveRun,
    BranchAndLock,
    Files,
    TestsAndBuilds,
    WorkOrder,
    FeishuSync,
}

public enum ThreadTimelineItemKind
{
    MessagePrompt,
    MessageAgent,
    MessageComment,
    MessageSystem,
    StreamingText,
    StreamingReasoning,
    ToolCall,
    PlanSteps,
    PendingQuestion,
    ApprovalStatus,
    ReleaseSignOff,
    BuildJobCard,
    PendingOutbox,
}

/// <summary>Flat immutable virtualized timeline row consumed by WinUI <c>ItemsRepeater</c> (<c>x:Bind</c>).</summary>
public sealed record ThreadTimelineItem(
    string Id,
    long? Seq,
    ThreadTimelineItemKind Kind,
    string SenderLabel,
    string TimestampLabel,
    string BodyText,
    string StatusLabel,
    StatusChipTone StatusTone,
    string IconKey,
    string? SecondaryMeta = null,
    string? JobId = null,
    string? SignOffRequestId = null,
    string? ApprovalUrl = null,
    ImmutableArray<ArtifactChipModel> Artifacts = default,
    ImmutableArray<string> LogTailLines = default,
    bool CanCancelJob = false,
    bool IsMergedTurnGroup = false,
    int MergedPromptCount = 0);

public sealed record ArtifactChipModel(
    string Name,
    string FormattedSize,
    string ShortSha,
    string RetentionClass,
    string JobId);

/// <summary>Grouped queued message entry highlighting <c>turn.queue.merge_same_sender</c> merging behavior (R49).</summary>
public sealed record QueuedMessageRowModel(
    string MessageId,
    long Seq,
    string SenderId,
    string Text,
    bool CanEditOrWithdraw,
    bool MergesWithPrevious,
    int MergeGroupSize);

public sealed record ThreadInterruptedSummary(
    ImmutableArray<SideEffectRecord> ConfirmedItems,
    ImmutableArray<string> ConfirmedLabels,
    ImmutableArray<SideEffectRecord> UncertainItems)
{
    public int UnresolvedCount => UncertainItems.Length;
    public bool IsEmpty => ConfirmedItems.IsEmpty && ConfirmedLabels.IsEmpty && UncertainItems.IsEmpty;
}

/// <summary>
/// Bounded append-only line buffer for virtualized terminal/build log surfaces in P05 &amp; P08.
/// Avoids string reallocation churn when streaming thousands of lines at 60 fps (§8.2, §8.8).
/// </summary>
public sealed class VirtualizedLogBuffer
{
    private readonly int _maxLines;
    private readonly List<string> _lines = new();
    private string _partialLine = string.Empty;
    private long _totalLinesReceived;

    public VirtualizedLogBuffer(int maxLines = 4_000)
    {
        _maxLines = Math.Max(64, maxLines);
    }

    public int Count => _lines.Count + (string.IsNullOrEmpty(_partialLine) ? 0 : 1);
    public long TotalLinesReceived => _totalLinesReceived;

    public void Clear()
    {
        _lines.Clear();
        _partialLine = string.Empty;
        _totalLinesReceived = 0;
    }

    public void AppendChunk(string chunk)
    {
        if (string.IsNullOrEmpty(chunk))
        {
            return;
        }

        var normalized = chunk.Replace("\r\n", "\n", StringComparison.Ordinal).Replace('\r', '\n');
        var combined = _partialLine + normalized;
        var parts = combined.Split('\n');

        for (var i = 0; i < parts.Length - 1; i++)
        {
            _lines.Add(parts[i]);
            _totalLinesReceived++;
        }

        _partialLine = parts[^1];

        if (_lines.Count > _maxLines)
        {
            var trim = _lines.Count - _maxLines;
            _lines.RemoveRange(0, trim);
        }
    }

    public void AppendLine(string line)
    {
        AppendChunk((line ?? string.Empty) + "\n");
    }

    public IReadOnlyList<string> SnapshotLines()
    {
        if (string.IsNullOrEmpty(_partialLine))
        {
            return _lines.ToArray();
        }

        var result = new string[_lines.Count + 1];
        _lines.CopyTo(result, 0);
        result[_lines.Count] = _partialLine;
        return result;
    }

    public IReadOnlyList<string> Tail(int count)
    {
        var all = SnapshotLines();
        if (all.Count <= count)
        {
            return all;
        }

        return all.Skip(all.Count - count).ToArray();
    }
}

/// <summary>ViewModel for P05 Thread live shared session (WP-153).</summary>
public sealed class ThreadViewModel : ObservableObject, IDisposable
{
    private readonly IWorkspaceRpcClient _rpc;
    private readonly HubStatusStore _hubStatus;
    private readonly GuildCacheStore? _cacheStore;
    private readonly GuildOutboxStore? _outboxStore;
    private readonly IGuildClock _clock;
    private readonly TimeZoneInfo _timeZone;
    private readonly int _coalesceIntervalMs;

    private readonly object _streamGate = new();
    private ThreadState _pendingReducedState;
    private bool _hasPendingPublish;
    private CancellationTokenSource? _coalesceCts;
    private bool _disposed;

    private ThreadState _threadState;
    private ImmutableArray<ThreadTimelineItem> _timelineItems = ImmutableArray<ThreadTimelineItem>.Empty;
    private ImmutableArray<ArtifactChipModel> _artifacts = ImmutableArray<ArtifactChipModel>.Empty;
    private ImmutableArray<PendingOutboxMessage> _pendingOutbox = ImmutableArray<PendingOutboxMessage>.Empty;
    private readonly VirtualizedLogBuffer _logBuffer = new();
    private GuildLocale _locale = GuildLocale.En;
    private MemberRecord? _currentMember;

    private string _composerText = string.Empty;
    private ThreadComposerMode _composerMode = ThreadComposerMode.Queue;
    private string? _replyToMessageId;
    private string? _editingQueuedMessageId;
    private string _editingQueuedMessageText = string.Empty;
    private string _continueNoteText = string.Empty;
    private bool _mergeSameSenderEnabled;
    private bool _isOffline;
    private bool _isLoading;
    private bool _isSending;
    private bool _isDraftSaved;
    private bool _isInspectorVisible = true;
    private bool _isCatchUpExpanded = true;
    private ThreadInspectorTab _selectedInspectorTab = ThreadInspectorTab.LiveRun;
    private string? _errorMessage;
    private long? _highlightedSeq;
    private int _uiPublishCount;
    private int _coalescedFrameCount;

    public ThreadViewModel(
        string threadId,
        IWorkspaceRpcClient rpc,
        HubStatusStore hubStatus,
        GuildCacheStore? cacheStore = null,
        GuildOutboxStore? outboxStore = null,
        IGuildClock? clock = null,
        TimeZoneInfo? timeZone = null,
        int coalesceIntervalMs = 16)
    {
        ThreadId = string.IsNullOrWhiteSpace(threadId)
            ? throw new ArgumentException("Thread ID is required.", nameof(threadId))
            : threadId;
        _rpc = rpc ?? throw new ArgumentNullException(nameof(rpc));
        _hubStatus = hubStatus ?? throw new ArgumentNullException(nameof(hubStatus));
        _cacheStore = cacheStore;
        _outboxStore = outboxStore ?? (cacheStore is not null ? new GuildOutboxStore(cacheStore) : null);
        _clock = clock ?? hubStatus.Clock;
        _timeZone = timeZone ?? TimeZoneInfo.Local;
        _coalesceIntervalMs = Math.Max(0, coalesceIntervalMs);

        var initial = ThreadState.Initial($"thread:{ThreadId}");
        _threadState = initial;
        _pendingReducedState = initial;
    }

    public string ThreadId { get; }
    public ThreadState ThreadState => _threadState;
    public ImmutableArray<ThreadTimelineItem> TimelineItems => _timelineItems;
    public ImmutableArray<ArtifactChipModel> Artifacts => _artifacts;
    public ImmutableArray<PendingOutboxMessage> PendingOutbox => _pendingOutbox;
    public VirtualizedLogBuffer LogBuffer => _logBuffer;
    public int UiPublishCount => _uiPublishCount;
    public int CoalescedFrameCount => _coalescedFrameCount;

    public GuildLocale Locale
    {
        get => _locale;
        set
        {
            if (SetProperty(ref _locale, value))
            {
                RebuildProjections();
            }
        }
    }

    public MemberRecord? CurrentMember
    {
        get => _currentMember;
        set
        {
            if (SetProperty(ref _currentMember, value))
            {
                OnPropertyChanged(nameof(RoleSet));
                RebuildProjections();
            }
        }
    }

    public WorkspaceRoleSet RoleSet => WorkspaceRoleSet.FromMember(_currentMember, _hubStatus.IsAdmin);

    /// <summary>Policy <c>turn.queue.merge_same_sender</c> (R49, default false).</summary>
    public bool MergeSameSenderEnabled
    {
        get => _mergeSameSenderEnabled;
        set
        {
            if (SetProperty(ref _mergeSameSenderEnabled, value))
            {
                OnPropertyChanged(nameof(QueuedRows));
            }
        }
    }

    public bool IsOffline
    {
        get => _isOffline;
        set => SetProperty(ref _isOffline, value);
    }

    public bool IsPrivateThread
        => _threadState.Thread?.Visibility == ProtoEnumName.Get(ThreadVisibility.Private);

    public bool IsRunningTurn => _threadState.RunningTurn is not null;

    public bool IsInterrupted
    {
        get
        {
            if (_threadState.Interrupted is not null) return true;
            if (_threadState.Thread?.Status == ProtoEnumName.Get(ThreadStatus.Interrupted)) return true;
            var uncertain = ProtoEnumName.Get(SideEffectState.Uncertain);
            return _threadState.SideEffects.Any(s => s.State == uncertain);
        }
    }

    public ThreadInterruptedSummary InterruptedSummary
    {
        get
        {
            var confirmedState = ProtoEnumName.Get(SideEffectState.Confirmed);
            var uncertainState = ProtoEnumName.Get(SideEffectState.Uncertain);
            var plannedState = ProtoEnumName.Get(SideEffectState.Planned);

            var confirmed = _threadState.SideEffects.Where(s => s.State == confirmedState).ToImmutableArray();
            var uncertainList = _threadState.SideEffects
                .Where(s => s.State == uncertainState || s.State == plannedState)
                .ToList();

            var seenIds = new HashSet<string>(_threadState.SideEffects.Select(static s => s.Id), StringComparer.Ordinal);
            if (_threadState.Interrupted is { } inter)
            {
                foreach (var rawId in inter.Uncertain)
                {
                    if (!string.IsNullOrEmpty(rawId) && seenIds.Add(rawId))
                    {
                        uncertainList.Add(new SideEffectRecord
                        {
                            Id = rawId,
                            ThreadId = ThreadId,
                            Kind = "external.action",
                            Target = rawId,
                            State = uncertainState,
                        });
                    }
                }
            }

            return new ThreadInterruptedSummary(
                ConfirmedItems: confirmed,
                ConfirmedLabels: _threadState.Interrupted?.Confirmed ?? ImmutableArray<string>.Empty,
                UncertainItems: uncertainList.ToImmutableArray());
        }
    }

    public string ComposerText
    {
        get => _composerText;
        set
        {
            if (SetProperty(ref _composerText, value))
            {
                PersistDraft(value);
            }
        }
    }

    public ThreadComposerMode ComposerMode
    {
        get => _composerMode;
        set => SetProperty(ref _composerMode, value);
    }

    public string? ReplyToMessageId
    {
        get => _replyToMessageId;
        set => SetProperty(ref _replyToMessageId, value);
    }

    public string? EditingQueuedMessageId
    {
        get => _editingQueuedMessageId;
        set => SetProperty(ref _editingQueuedMessageId, value);
    }

    public string EditingQueuedMessageText
    {
        get => _editingQueuedMessageText;
        set => SetProperty(ref _editingQueuedMessageText, value);
    }

    public string ContinueNoteText
    {
        get => _continueNoteText;
        set => SetProperty(ref _continueNoteText, value);
    }

    public bool IsLoading
    {
        get => _isLoading;
        private set => SetProperty(ref _isLoading, value);
    }

    public bool IsSending
    {
        get => _isSending;
        private set => SetProperty(ref _isSending, value);
    }

    public bool IsDraftSaved
    {
        get => _isDraftSaved;
        private set => SetProperty(ref _isDraftSaved, value);
    }

    public bool IsInspectorVisible
    {
        get => _isInspectorVisible;
        set => SetProperty(ref _isInspectorVisible, value);
    }

    public bool IsCatchUpExpanded
    {
        get => _isCatchUpExpanded;
        set => SetProperty(ref _isCatchUpExpanded, value);
    }

    public ThreadInspectorTab SelectedInspectorTab
    {
        get => _selectedInspectorTab;
        set => SetProperty(ref _selectedInspectorTab, value);
    }

    public string? ErrorMessage
    {
        get => _errorMessage;
        private set => SetProperty(ref _errorMessage, value);
    }

    public long? HighlightedSeq
    {
        get => _highlightedSeq;
        set => SetProperty(ref _highlightedSeq, value);
    }

    /// <summary>
    /// Projected shared message queue with consecutive <c>merge_same_sender</c> group metadata (R49).
    /// When <see cref="MergeSameSenderEnabled"/> is true, consecutive queued prompts from the SAME sender
    /// are visually grouped into one upcoming turn; co-senders remain separate!
    /// </summary>
    public IReadOnlyList<QueuedMessageRowModel> QueuedRows
    {
        get
        {
            var queued = _threadState.Queued;
            if (queued.IsEmpty)
            {
                return Array.Empty<QueuedMessageRowModel>();
            }

            var meId = _currentMember?.Id ?? string.Empty;
            var leadOrAdmin = RoleSet.IsLeadOrHigher;
            var groupSizes = new int[queued.Length];

            var idx = 0;
            while (idx < queued.Length)
            {
                var end = idx + 1;
                if (_mergeSameSenderEnabled && !string.IsNullOrEmpty(queued[idx].SenderId))
                {
                    while (end < queued.Length && string.Equals(queued[end].SenderId, queued[idx].SenderId, StringComparison.Ordinal))
                    {
                        end++;
                    }
                }

                var size = end - idx;
                for (var j = idx; j < end; j++)
                {
                    groupSizes[j] = size;
                }

                idx = end;
            }

            var rows = new QueuedMessageRowModel[queued.Length];
            for (var i = 0; i < queued.Length; i++)
            {
                var m = queued[i];
                var mergesWithPrev = _mergeSameSenderEnabled
                    && i > 0
                    && !string.IsNullOrEmpty(m.SenderId)
                    && string.Equals(queued[i - 1].SenderId, m.SenderId, StringComparison.Ordinal);
                var canEdit = leadOrAdmin || string.IsNullOrEmpty(meId) || string.Equals(m.SenderId, meId, StringComparison.Ordinal);
                rows[i] = new QueuedMessageRowModel(
                    MessageId: m.Id,
                    Seq: m.Seq,
                    SenderId: m.SenderId,
                    Text: m.Text,
                    CanEditOrWithdraw: canEdit,
                    MergesWithPrevious: mergesWithPrev,
                    MergeGroupSize: groupSizes[i]);
            }

            return rows;
        }
    }

    /// <summary>8 GB lean memory/pressure banner (R48: expected duration + next step).</summary>
    public (bool Visible, string Title, string Body, StatusChipTone Tone) GetMemoryPressureBanner(GuildLocale locale)
    {
        var status = _hubStatus.CurrentStatus;
        var memKind = ProtoEnumName.Get(DegradedKind.MemoryPressure);
        var hasDegraded = status?.Degraded.Any(r => r.Kind == memKind) == true;
        var waitingMem = string.Equals(_threadState.Waiting?.Reason, "memory_pressure", StringComparison.OrdinalIgnoreCase)
            || string.Equals(_threadState.Waiting?.Reason, "memory_guard", StringComparison.OrdinalIgnoreCase)
            || string.Equals(_threadState.Thread?.WaitingReason, "memory_pressure", StringComparison.OrdinalIgnoreCase);
        var isLeanPressure = string.Equals(status?.Memory?.Pressure, "warn", StringComparison.OrdinalIgnoreCase)
            || string.Equals(status?.Memory?.Pressure, "critical", StringComparison.OrdinalIgnoreCase);

        if (!hasDegraded && !waitingMem && !isLeanPressure)
        {
            return (false, string.Empty, string.Empty, StatusChipTone.Neutral);
        }

        var tone = string.Equals(status?.Memory?.Pressure, "critical", StringComparison.OrdinalIgnoreCase)
            ? StatusChipTone.Critical
            : StatusChipTone.Warning;

        return (
            true,
            WorkspaceL10n.Format(locale, "win.thread.memoryBanner.title"),
            WorkspaceL10n.Format(locale, "win.thread.memoryBanner.body"),
            tone);
    }

    /// <summary>
    /// Dynamic heavy-job / exclusive-window wait banner for this thread (R13, R14, R37, R48).
    /// Strictly uses configured <c>{start}</c>, <c>{end}</c>, <c>{countdown}</c>; never hardcodes clock literals.
    /// </summary>
    public string? GetHeavyWindowWaitBanner(GuildLocale locale, long? nowMs = null)
    {
        var window = _hubStatus.CurrentStatus?.Window;
        var now = nowMs ?? _clock.UtcNowMs();
        var waiting = _threadState.Waiting;
        var isTurnWaitingWindow = string.Equals(waiting?.Reason, "exclusive_window", StringComparison.OrdinalIgnoreCase)
            || string.Equals(_threadState.Thread?.WaitingReason, "exclusive_window", StringComparison.OrdinalIgnoreCase);
        var hasWindowJob = _threadState.Jobs.Any(j => BuildJobPresentation.IsActiveState(j.State) && BuildJobPresentation.IsWindowWaiting(j));

        if (!isTurnWaitingWindow && !hasWindowJob && !(window is { Active: true } && _hubStatus.ShouldShowWindowBanner(now)))
        {
            return null;
        }

        var start = BuildJobPresentation.ResolveWindowStart(window, locale, _timeZone);
        if (string.IsNullOrEmpty(start) && waiting?.Detail?.WindowStartAt is > 0)
        {
            start = GuildL10n.FormatClockTime(waiting.Detail.WindowStartAt.Value, locale, clock24H: true, _timeZone);
        }

        var end = BuildJobPresentation.ResolveWindowEnd(window, locale, _timeZone);
        if (string.IsNullOrEmpty(end) && waiting?.Detail?.WindowEndAt is > 0)
        {
            end = GuildL10n.FormatClockTime(waiting.Detail.WindowEndAt.Value, locale, clock24H: true, _timeZone);
        }

        if (isTurnWaitingWindow || window is { Active: true })
        {
            if (window is { Manual: true } && !string.IsNullOrEmpty(window.ManualBy) && window.ManualAt is > 0 && !string.IsNullOrEmpty(end))
            {
                var at = GuildL10n.FormatClockTime(window.ManualAt.Value, locale, clock24H: true, _timeZone);
                return WorkspaceL10n.Format(locale, "window.banner.manual", ("name", window.ManualBy), ("time", at), ("end", end));
            }

            if (!string.IsNullOrEmpty(end))
            {
                var targetEnd = waiting?.Detail?.WindowEndAt ?? window?.NextEndAt;
                if (targetEnd.HasValue)
                {
                    var countdown = GuildL10n.Shared.FormatCountdown(Math.Max(0L, (targetEnd.Value - now) / 1000L), locale);
                    return WorkspaceL10n.Format(locale, "window.banner.coding", ("end", end), ("countdown", countdown));
                }

                return WorkspaceL10n.Format(locale, "turn.wait.heavyWindow", ("end", end));
            }
        }

        if (hasWindowJob)
        {
            return BuildJobPresentation.FormatHeavyWindowWaitText(window, locale, _timeZone);
        }

        return _hubStatus.FormatWindowBanner(locale, clock24H: true, _timeZone, now);
    }

    /// <summary>True when any job on this thread failed or requires a node on 8 GB baseline (§4.11).</summary>
    public bool HasNodeRequiredJob
        => _threadState.Jobs.Any(static j => j.NodeRequired || string.Equals(j.EndReason, GuildErrorReason.NoHeavyBuilder, StringComparison.Ordinal));

    /// <summary>Neutral 8 GB baseline hardware chip presentation (always Neutral tone, R46).</summary>
    public (string Label, StatusChipTone Tone) GetProfileChip(GuildLocale locale)
    {
        var (label, _, tone) = _hubStatus.GetProfileChipPresentation(locale);
        return (label, tone);
    }

    // ---- Loading & Cache Hydration ----

    public async Task LoadAsync(CancellationToken ct = default)
    {
        IsLoading = true;
        ErrorMessage = null;
        try
        {
            RestoreDraftAndOutbox();
            var (thread, catchUp, decisions) = await _rpc.GetThreadAsync(ThreadId, ct).ConfigureAwait(false);
            var (history, _) = await _rpc.GetThreadHistoryAsync(ThreadId, beforeSeq: 0, limit: 100, ct).ConfigureAwait(false);

            var hydrated = _threadState with
            {
                Thread = thread,
                CatchUp = catchUp ?? _threadState.CatchUp,
                Decisions = decisions.ToImmutableArray(),
                Messages = history.Count > 0 ? history.ToImmutableArray() : _threadState.Messages,
            };

            PublishThreadStateImmediate(hydrated);
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
        }
        finally
        {
            IsLoading = false;
        }
    }

    public void RestoreDraftAndOutbox()
    {
        if (_cacheStore is not null)
        {
            var draft = _cacheStore.LoadDraft(ThreadId);
            if (draft is not null && !string.IsNullOrEmpty(draft.Text) && string.IsNullOrEmpty(_composerText))
            {
                _composerText = draft.Text;
                _isDraftSaved = true;
                OnPropertyChanged(nameof(ComposerText));
                OnPropertyChanged(nameof(IsDraftSaved));
            }
        }

        if (_outboxStore is not null)
        {
            _pendingOutbox = _outboxStore.ListPending(ThreadId).ToImmutableArray();
            OnPropertyChanged(nameof(PendingOutbox));
        }
    }

    // ---- Coalesced Streaming Reduction (16 ms display-frame batching) ----

    /// <summary>
    /// Reduces a <see cref="ServerFrame"/> off the UI publish path and coalesces rapid streaming deltas
    /// so at most 1 UI projection publish occurs per <c>_coalesceIntervalMs</c> window (§8.2, §8.8).
    /// </summary>
    public void IngestStreamFrame(ServerFrame frame)
    {
        ArgumentNullException.ThrowIfNull(frame);
        if (_disposed) return;

        bool scheduleTimer;
        lock (_streamGate)
        {
            var next = ThreadReducer.Reduce(_pendingReducedState, frame);
            if (ReferenceEquals(next, _pendingReducedState))
            {
                return;
            }

            _pendingReducedState = next;
            _coalescedFrameCount++;

            if (frame.FrameCase == ServerFrame.FrameOneofCase.Event &&
                frame.Event?.PayloadCase == Event.PayloadOneofCase.AgentTerminalOutput &&
                frame.Event.AgentTerminalOutput is not null)
            {
                var decoded = Encoding.UTF8.GetString(frame.Event.AgentTerminalOutput.Data.ToByteArray());
                _logBuffer.AppendChunk(decoded);
            }

            if (_coalesceIntervalMs <= 0)
            {
                _hasPendingPublish = false;
                PublishThreadStateImmediate(_pendingReducedState);
                return;
            }

            scheduleTimer = !_hasPendingPublish;
            _hasPendingPublish = true;
        }

        if (scheduleTimer)
        {
            ScheduleCoalescedFlush();
        }
    }

    /// <summary>Immediately flushes any coalesced streaming reductions to UI properties.</summary>
    public void FlushCoalescedUpdates()
    {
        ThreadState snapshot;
        lock (_streamGate)
        {
            _coalesceCts?.Cancel();
            _coalesceCts?.Dispose();
            _coalesceCts = null;
            if (!_hasPendingPublish)
            {
                return;
            }

            _hasPendingPublish = false;
            snapshot = _pendingReducedState;
        }

        PublishThreadStateImmediate(snapshot);
    }

    /// <summary>Applies a <see cref="ThreadState"/> immediately (for tests or snapshot hydration).</summary>
    public void PublishThreadStateImmediate(ThreadState next)
    {
        ArgumentNullException.ThrowIfNull(next);
        lock (_streamGate)
        {
            _pendingReducedState = next;
            _hasPendingPublish = false;
        }

        _threadState = next;
        _uiPublishCount++;
        ExtractLogsFromTools(next);
        RebuildProjections();
        OnPropertyChanged(nameof(ThreadState));
        OnPropertyChanged(nameof(IsPrivateThread));
        OnPropertyChanged(nameof(IsRunningTurn));
        OnPropertyChanged(nameof(IsInterrupted));
        OnPropertyChanged(nameof(InterruptedSummary));
        OnPropertyChanged(nameof(QueuedRows));
        OnPropertyChanged(nameof(HasNodeRequiredJob));
        OnPropertyChanged(nameof(UiPublishCount));
    }

    private void ScheduleCoalescedFlush()
    {
        var cts = new CancellationTokenSource();
        lock (_streamGate)
        {
            _coalesceCts?.Cancel();
            _coalesceCts?.Dispose();
            _coalesceCts = cts;
        }

        _ = Task.Run(async () =>
        {
            try
            {
                await Task.Delay(_coalesceIntervalMs, cts.Token).ConfigureAwait(false);
                FlushCoalescedUpdates();
            }
            catch (OperationCanceledException)
            {
                // Replaced by immediate flush or disposal.
            }
        });
    }

    // ---- Composer, Queue Edit/Withdraw, Steer, Stop & Offline Outbox ----

    public async Task<bool> SendComposerMessageAsync(CancellationToken ct = default)
    {
        var trimmed = (_composerText ?? string.Empty).Trim();
        if (string.IsNullOrEmpty(trimmed) || _isSending)
        {
            return false;
        }

        ErrorMessage = null;
        var clientMsgId = GuildUuidV7.Generate();
        var wireMode = _composerMode == ThreadComposerMode.Steer ? MessageMode.Steer : MessageMode.Queue;

        if (_isOffline)
        {
            if (_outboxStore is not null)
            {
                _outboxStore.Enqueue(
                    ThreadId,
                    trimmed,
                    _clock.UtcNowMs(),
                    clientMsgId,
                    ProtoEnumName.Get(wireMode));
                _pendingOutbox = _outboxStore.ListPending(ThreadId).ToImmutableArray();
                OnPropertyChanged(nameof(PendingOutbox));
            }

            ClearComposerAndDraft();
            RebuildProjections();
            return true;
        }

        IsSending = true;
        try
        {
            var req = new SendMessageRequest
            {
                Thread = ThreadId,
                ClientMsgId = clientMsgId,
                Text = trimmed,
                Mode = wireMode,
                ReplyToId = _replyToMessageId ?? string.Empty,
            };

            var (msg, _) = await _rpc.SendMessageAsync(req, ct).ConfigureAwait(false);
            var msgs = ProtoConverters.Upsert(_threadState.Messages, msg, m => m.Id == msg.Id);
            var queued = _threadState.Queued;
            var runningTurn = _threadState.RunningTurn;

            if (msg.State == ProtoEnumName.Get(MessageState.Queued))
            {
                queued = ProtoConverters.Upsert(queued, msg, m => m.Id == msg.Id);
            }

            if (wireMode == MessageMode.Steer && runningTurn is not null)
            {
                runningTurn = runningTurn with { State = ProtoEnumName.Get(TurnState.Steering) };
            }

            var nextThread = _threadState.Thread is not null
                ? _threadState.Thread with { QueuedMessages = queued.Length }
                : null;

            ClearComposerAndDraft();
            PublishThreadStateImmediate(_threadState with
            {
                Messages = msgs,
                Queued = queued,
                RunningTurn = runningTurn,
                Thread = nextThread,
            });
            return true;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return false;
        }
        finally
        {
            IsSending = false;
        }
    }

    public async Task<OutboxFlushResult?> SetOfflineAndFlushIfReconnectedAsync(bool offline, CancellationToken ct = default)
    {
        var wasOffline = _isOffline;
        IsOffline = offline;
        if (!wasOffline || offline || _outboxStore is null)
        {
            return null;
        }

        var result = await _outboxStore.FlushAsync(async (pending, token) =>
        {
            var mode = string.Equals(pending.Mode, "MESSAGE_MODE_STEER", StringComparison.Ordinal)
                ? MessageMode.Steer
                : MessageMode.Queue;
            var (sent, _) = await _rpc.SendMessageAsync(new SendMessageRequest
            {
                Thread = pending.ThreadId,
                ClientMsgId = pending.ClientMsgId,
                Text = pending.Text,
                Mode = mode,
            }, token).ConfigureAwait(false);

            PublishThreadStateImmediate(_threadState with
            {
                Messages = ProtoConverters.Upsert(_threadState.Messages, sent, m => m.Id == sent.Id),
                Queued = sent.State == ProtoEnumName.Get(MessageState.Queued)
                    ? ProtoConverters.Upsert(_threadState.Queued, sent, m => m.Id == sent.Id)
                    : _threadState.Queued,
            });
        }, ct).ConfigureAwait(false);

        _pendingOutbox = _outboxStore.ListPending(ThreadId).ToImmutableArray();
        OnPropertyChanged(nameof(PendingOutbox));
        RebuildProjections();
        return result;
    }

    public void BeginEditQueuedMessage(string messageId)
    {
        var msg = _threadState.Queued.FirstOrDefault(m => m.Id == messageId);
        if (msg is null) return;
        EditingQueuedMessageId = msg.Id;
        EditingQueuedMessageText = msg.Text;
    }

    public async Task<bool> SaveEditedQueuedMessageAsync(CancellationToken ct = default)
    {
        if (string.IsNullOrEmpty(_editingQueuedMessageId)) return false;
        var trimmed = (_editingQueuedMessageText ?? string.Empty).Trim();
        if (string.IsNullOrEmpty(trimmed)) return false;

        ErrorMessage = null;
        try
        {
            var updated = await _rpc.EditQueuedMessageAsync(_editingQueuedMessageId, trimmed, ct).ConfigureAwait(false);
            var msgs = ProtoConverters.Upsert(_threadState.Messages, updated, m => m.Id == updated.Id);
            var queued = ProtoConverters.Upsert(_threadState.Queued, updated, m => m.Id == updated.Id);
            EditingQueuedMessageId = null;
            EditingQueuedMessageText = string.Empty;
            PublishThreadStateImmediate(_threadState with { Messages = msgs, Queued = queued });
            return true;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return false;
        }
    }

    public async Task<bool> WithdrawQueuedMessageAsync(string messageId, CancellationToken ct = default)
    {
        ErrorMessage = null;
        try
        {
            var withdrawn = await _rpc.WithdrawQueuedMessageAsync(messageId, ct).ConfigureAwait(false);
            var msgs = ProtoConverters.Upsert(_threadState.Messages, withdrawn, m => m.Id == withdrawn.Id);
            var queued = ProtoConverters.RemoveWhere(_threadState.Queued, m => m.Id == messageId);
            var nextThread = _threadState.Thread is not null
                ? _threadState.Thread with { QueuedMessages = queued.Length }
                : null;
            if (_editingQueuedMessageId == messageId)
            {
                EditingQueuedMessageId = null;
                EditingQueuedMessageText = string.Empty;
            }

            PublishThreadStateImmediate(_threadState with { Messages = msgs, Queued = queued, Thread = nextThread });
            return true;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return false;
        }
    }

    public async Task<bool> StopRunningTurnAsync(CancellationToken ct = default)
    {
        var turnId = _threadState.RunningTurn?.Id;
        if (string.IsNullOrEmpty(turnId)) return false;

        ErrorMessage = null;
        try
        {
            await _rpc.StopTurnAsync(ThreadId, turnId, ct).ConfigureAwait(false);
            var stoppedTurn = _threadState.RunningTurn! with { State = ProtoEnumName.Get(TurnState.Stopped) };
            var nextThread = _threadState.Thread is not null
                ? _threadState.Thread with { Status = ProtoEnumName.Get(ThreadStatus.Stopped) }
                : null;
            PublishThreadStateImmediate(_threadState with
            {
                RunningTurn = null,
                LastTurn = stoppedTurn,
                Thread = nextThread,
            });
            return true;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return false;
        }
    }

    // ---- Interrupted Recovery, Side-Effect Resolution, Sign-Off & Collaboration ----

    public async Task<string?> ContinueInterruptedAsync(CancellationToken ct = default)
    {
        ErrorMessage = null;
        try
        {
            var turnId = await _rpc.ContinueThreadAsync(ThreadId, _continueNoteText, ct).ConfigureAwait(false);
            ContinueNoteText = string.Empty;
            var nextThread = _threadState.Thread is not null
                ? _threadState.Thread with { Status = ProtoEnumName.Get(ThreadStatus.Running) }
                : null;
            PublishThreadStateImmediate(_threadState with { Interrupted = null, Thread = nextThread });
            return turnId;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return null;
        }
    }

    public async Task<string?> RestartInterruptedAsync(CancellationToken ct = default)
    {
        ErrorMessage = null;
        try
        {
            var turnId = await _rpc.RestartThreadAsync(ThreadId, ct).ConfigureAwait(false);
            var nextThread = _threadState.Thread is not null
                ? _threadState.Thread with { Status = ProtoEnumName.Get(ThreadStatus.Running) }
                : null;
            PublishThreadStateImmediate(_threadState with { Interrupted = null, Thread = nextThread });
            return turnId;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return null;
        }
    }

    public async Task<SideEffectRecord?> ResolveSideEffectAsync(string sideEffectId, SideEffectAction action, CancellationToken ct = default)
    {
        ErrorMessage = null;
        try
        {
            var updated = await _rpc.ResolveSideEffectAsync(sideEffectId, action, ct).ConfigureAwait(false);
            var nextEffects = ProtoConverters.Upsert(_threadState.SideEffects, updated, s => s.Id == updated.Id);
            var nextInterrupted = _threadState.Interrupted;
            if (nextInterrupted is not null)
            {
                var remUncertain = nextInterrupted.Uncertain.Remove(sideEffectId);
                nextInterrupted = nextInterrupted with { Uncertain = remUncertain };
            }

            PublishThreadStateImmediate(_threadState with { SideEffects = nextEffects, Interrupted = nextInterrupted });
            return updated;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return null;
        }
    }

    public async Task<SignOffRequestRecord?> SignOffReleaseAsync(string requestId, SignOffDecision decision, string note = "", CancellationToken ct = default)
    {
        if (!RoleSet.IsReleaseManager && !RoleSet.IsOwner) return null;
        ErrorMessage = null;
        try
        {
            var updated = await _rpc.SignOffReleaseAsync(requestId, decision, note, ct).ConfigureAwait(false);
            var nextSignoffs = ProtoConverters.Upsert(_threadState.Signoffs, updated, s => s.RequestId == updated.RequestId);
            PublishThreadStateImmediate(_threadState with { Signoffs = nextSignoffs });
            return updated;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return null;
        }
    }

    public async Task<BuildJobRecord?> CancelThreadJobAsync(string jobId, CancellationToken ct = default)
    {
        ErrorMessage = null;
        try
        {
            var cancelled = await _rpc.CancelJobAsync(jobId, ct: ct).ConfigureAwait(false);
            var nextJobs = ProtoConverters.Upsert(_threadState.Jobs, cancelled, j => j.Id == cancelled.Id);
            PublishThreadStateImmediate(_threadState with { Jobs = nextJobs });
            return cancelled;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return null;
        }
    }

    public async Task<MessageRecord?> AddCommentAsync(string text, string replyToId = "", CancellationToken ct = default)
    {
        if (string.IsNullOrWhiteSpace(text)) return null;
        ErrorMessage = null;
        try
        {
            var comment = await _rpc.AddCommentAsync(ThreadId, text.Trim(), replyToId, ct).ConfigureAwait(false);
            PublishThreadStateImmediate(_threadState with { Messages = ProtoConverters.Upsert(_threadState.Messages, comment, m => m.Id == comment.Id) });
            return comment;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return null;
        }
    }

    public async Task<DecisionRecord?> PinDecisionAsync(string messageId, string what, string why, CancellationToken ct = default)
    {
        if (string.IsNullOrWhiteSpace(what)) return null;
        ErrorMessage = null;
        try
        {
            var dec = await _rpc.PinDecisionAsync(ThreadId, messageId, what.Trim(), why.Trim(), ct).ConfigureAwait(false);
            PublishThreadStateImmediate(_threadState with { Decisions = ProtoConverters.Upsert(_threadState.Decisions, dec, d => d.Id == dec.Id) });
            return dec;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return null;
        }
    }

    public async Task<CatchUpCardState?> SaveCatchUpCardAsync(string text, CancellationToken ct = default)
    {
        ErrorMessage = null;
        try
        {
            var ver = _threadState.CatchUp?.Version ?? 0;
            var card = await _rpc.EditCatchUpCardAsync(ThreadId, text, ver, ct).ConfigureAwait(false);
            PublishThreadStateImmediate(_threadState with { CatchUp = card });
            return card;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return null;
        }
    }

    public async Task<ThreadRecord?> MarkDoneAsync(CancellationToken ct = default)
    {
        ErrorMessage = null;
        try
        {
            var done = await _rpc.MarkThreadDoneAsync(ThreadId, ct).ConfigureAwait(false);
            PublishThreadStateImmediate(_threadState with { Thread = done });
            return done;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return null;
        }
    }

    // ---- Internal Projection Builder ----

    private void RebuildProjections()
    {
        var items = ImmutableArray.CreateBuilder<ThreadTimelineItem>();
        var artifactBuilder = ImmutableArray.CreateBuilder<ArtifactChipModel>();
        var now = _clock.UtcNowMs();
        var window = _hubStatus.CurrentStatus?.Window;
        var meId = _currentMember?.Id ?? string.Empty;
        var roleSet = RoleSet;

        var mergedTurnSeqs = new Dictionary<string, ImmutableArray<long>>(StringComparer.Ordinal);
        if (_threadState.RunningTurn is { MergedMessageSeqs.Length: > 1 } rt)
        {
            mergedTurnSeqs[rt.Id] = rt.MergedMessageSeqs;
        }

        if (_threadState.LastTurn is { MergedMessageSeqs.Length: > 1 } lt)
        {
            mergedTurnSeqs[lt.Id] = lt.MergedMessageSeqs;
        }

        foreach (var msg in _threadState.Messages.OrderBy(static m => m.Seq).ThenBy(static m => m.CreatedAt))
        {
            var kind = ResolveTimelineKind(msg.Kind);
            var sender = kind == ThreadTimelineItemKind.MessageAgent
                ? "Agent"
                : (string.IsNullOrEmpty(msg.SenderId) ? "System" : msg.SenderId);
            var ts = msg.CreatedAt > 0 ? GuildL10n.FormatClockTime(msg.CreatedAt, _locale, clock24H: true, _timeZone) : string.Empty;
            var isMerged = !string.IsNullOrEmpty(msg.TurnId) && mergedTurnSeqs.TryGetValue(msg.TurnId, out var seqs) && seqs.Contains(msg.Seq);
            var mergedCount = isMerged ? mergedTurnSeqs[msg.TurnId].Length : 0;
            var statusLabel = isMerged
                ? WorkspaceL10n.Format(_locale, "win.thread.queue.mergedBadge", ("count", mergedCount))
                : msg.State.Replace("MESSAGE_STATE_", string.Empty, StringComparison.Ordinal).ToLowerInvariant();
            var tone = msg.State == ProtoEnumName.Get(MessageState.Withdrawn)
                ? StatusChipTone.Neutral
                : (kind == ThreadTimelineItemKind.MessageAgent ? StatusChipTone.Brand : StatusChipTone.Info);

            items.Add(new ThreadTimelineItem(
                Id: $"msg:{msg.Id}",
                Seq: msg.Seq,
                Kind: kind,
                SenderLabel: sender,
                TimestampLabel: ts,
                BodyText: msg.Text,
                StatusLabel: statusLabel,
                StatusTone: tone,
                IconKey: kind == ThreadTimelineItemKind.MessageAgent ? "GhIconAiSparklePath" : "GhIconThreadPath",
                SecondaryMeta: msg.Mode == ProtoEnumName.Get(MessageMode.Steer) ? WorkspaceL10n.Format(_locale, "thread.composer.steer") : null,
                IsMergedTurnGroup: isMerged,
                MergedPromptCount: mergedCount));
        }

        foreach (var streamItem in _threadState.StreamingItems)
        {
            var isReasoning = string.Equals(streamItem.Kind, "reasoning", StringComparison.OrdinalIgnoreCase);
            items.Add(new ThreadTimelineItem(
                Id: $"stream:{streamItem.ItemId}:{streamItem.Kind}",
                Seq: null,
                Kind: isReasoning ? ThreadTimelineItemKind.StreamingReasoning : ThreadTimelineItemKind.StreamingText,
                SenderLabel: isReasoning ? "Reasoning" : "Agent (streaming)",
                TimestampLabel: string.Empty,
                BodyText: streamItem.Text,
                StatusLabel: WorkspaceL10n.Format(_locale, "thread.status.running"),
                StatusTone: StatusChipTone.Brand,
                IconKey: "GhIconAiSparklePath"));
        }

        foreach (var tool in _threadState.Tools)
        {
            items.Add(new ThreadTimelineItem(
                Id: $"tool:{tool.CallId}",
                Seq: null,
                Kind: ThreadTimelineItemKind.ToolCall,
                SenderLabel: !string.IsNullOrEmpty(tool.Title) ? tool.Title : tool.Tool,
                TimestampLabel: tool.ExitCode.HasValue ? WorkspaceL10n.Format(_locale, "win.builds.runDetail.exitCode", ("code", tool.ExitCode.Value)) : string.Empty,
                BodyText: !string.IsNullOrEmpty(tool.OutputSummary) ? tool.OutputSummary : tool.InputSummary,
                StatusLabel: tool.State,
                StatusTone: tool.ExitCode is > 0 ? StatusChipTone.Critical : StatusChipTone.Info,
                IconKey: "GhIconTerminalPath"));
        }

        if (!_threadState.Plan.IsEmpty)
        {
            var summary = string.Join("\n", _threadState.Plan.Select(static s => $"[{s.State}] {s.Title}"));
            items.Add(new ThreadTimelineItem(
                Id: "plan:active",
                Seq: null,
                Kind: ThreadTimelineItemKind.PlanSteps,
                SenderLabel: "Plan",
                TimestampLabel: $"{_threadState.Plan.Length}",
                BodyText: summary,
                StatusLabel: WorkspaceL10n.Format(_locale, "thread.status.running"),
                StatusTone: StatusChipTone.Info,
                IconKey: "GhIconBriefPath"));
        }

        if (_threadState.PendingQuestion is { } q)
        {
            items.Add(new ThreadTimelineItem(
                Id: $"question:{q.TurnId}",
                Seq: null,
                Kind: ThreadTimelineItemKind.PendingQuestion,
                SenderLabel: "Question",
                TimestampLabel: string.Empty,
                BodyText: q.Question,
                StatusLabel: string.Join(" · ", q.Options),
                StatusTone: StatusChipTone.Warning,
                IconKey: "GhIconAlertWarningPath"));
        }

        // Feishu approvals: read-only status + Open in Feishu ONLY (R6: zero Approve button!)
        foreach (var appr in _threadState.Approvals)
        {
            items.Add(new ThreadTimelineItem(
                Id: $"appr:{appr.ApprovalId}",
                Seq: null,
                Kind: ThreadTimelineItemKind.ApprovalStatus,
                SenderLabel: WorkspaceL10n.Format(_locale, "thread.signoff.redLineNote"),
                TimestampLabel: appr.Category,
                BodyText: appr.Summary,
                StatusLabel: appr.State,
                StatusTone: StatusChipTone.Warning,
                IconKey: "GhIconSigningPath",
                ApprovalUrl: $"https://applink.feishu.cn/client/approval/detail?instance_code={Uri.EscapeDataString(appr.FeishuInstance)}"));
        }

        // Release sign-off cards ("Sign off release" / "Decline", NEVER "Approve", R6)
        foreach (var signoff in _threadState.Signoffs)
        {
            items.Add(new ThreadTimelineItem(
                Id: $"signoff:{signoff.RequestId}",
                Seq: null,
                Kind: ThreadTimelineItemKind.ReleaseSignOff,
                SenderLabel: WorkspaceL10n.Format(_locale, "thread.signoff.title"),
                TimestampLabel: $"{signoff.AppKey} v{signoff.Version} ({signoff.BuildNumber})",
                BodyText: WorkspaceL10n.Format(_locale, "thread.signoff.status.held"),
                StatusLabel: signoff.State,
                StatusTone: StatusChipTone.Warning,
                IconKey: "GhIconSigningPath",
                SignOffRequestId: signoff.RequestId));
        }

        foreach (var job in _threadState.Jobs)
        {
            var st = BuildJobPresentation.GetStateMetadata(job.State, _locale);
            var route = BuildJobPresentation.GetQueueRouteDisplay(job, window, _locale, _timeZone);
            var eta = BuildJobPresentation.FormatEtaDisplayText(job, _locale, now, _timeZone);
            var chips = job.Artifacts.Select(a => new ArtifactChipModel(
                Name: a.Name,
                FormattedSize: BuildJobPresentation.FormatBinaryBytes(a.SizeBytes),
                ShortSha: a.Sha256.Length > 10 ? a.Sha256[..10] : a.Sha256,
                RetentionClass: a.RetentionClass,
                JobId: job.Id)).ToImmutableArray();
            artifactBuilder.AddRange(chips);

            var active = BuildJobPresentation.IsActiveState(job.State);
            var canCancel = active && (roleSet.IsLeadOrHigher || string.IsNullOrEmpty(meId) || job.InitiatorId == meId);
            var metaParts = new[] { route.Label, eta, route.WindowWaitText }.Where(static s => !string.IsNullOrWhiteSpace(s));

            items.Add(new ThreadTimelineItem(
                Id: $"job:{job.Id}",
                Seq: null,
                Kind: ThreadTimelineItemKind.BuildJobCard,
                SenderLabel: !string.IsNullOrEmpty(job.Title) ? job.Title : $"{BuildJobPresentation.GetKindLabel(job.Kind)} · {job.Id}",
                TimestampLabel: route.Label,
                BodyText: !string.IsNullOrEmpty(job.Summary) ? job.Summary : string.Join(" · ", metaParts),
                StatusLabel: st.Label,
                StatusTone: st.Tone,
                IconKey: st.IconKey,
                SecondaryMeta: string.Join(" · ", metaParts),
                JobId: job.Id,
                Artifacts: chips,
                LogTailLines: _logBuffer.Tail(20).ToImmutableArray(),
                CanCancelJob: canCancel));
        }

        foreach (var pending in _pendingOutbox)
        {
            items.Add(new ThreadTimelineItem(
                Id: $"outbox:{pending.ClientMsgId}",
                Seq: null,
                Kind: ThreadTimelineItemKind.PendingOutbox,
                SenderLabel: _currentMember?.Name ?? "You",
                TimestampLabel: GuildL10n.FormatClockTime(pending.CreatedAt, _locale, clock24H: true, _timeZone),
                BodyText: pending.Text,
                StatusLabel: WorkspaceL10n.Format(_locale, "thread.sync.pending"),
                StatusTone: StatusChipTone.Warning,
                IconKey: "GhIconClockEtaPath"));
        }

        _timelineItems = items.ToImmutable();
        _artifacts = artifactBuilder.ToImmutable();
        OnPropertyChanged(nameof(TimelineItems));
        OnPropertyChanged(nameof(Artifacts));
    }

    private void ExtractLogsFromTools(ThreadState state)
    {
        if (state.Tools.IsEmpty) return;
        foreach (var tool in state.Tools)
        {
            if (string.IsNullOrEmpty(tool.TerminalOutputBase64)) continue;
            try
            {
                var bytes = Convert.FromBase64String(tool.TerminalOutputBase64);
                var text = Encoding.UTF8.GetString(bytes);
                if (!string.IsNullOrEmpty(text) && _logBuffer.Count == 0)
                {
                    _logBuffer.AppendChunk(text);
                }
            }
            catch (FormatException)
            {
                // Ignore malformed base64 fixture.
            }
        }
    }

    private void PersistDraft(string value)
    {
        if (_cacheStore is null) return;
        _cacheStore.SaveDraft(ThreadId, value, _clock.UtcNowMs());
        IsDraftSaved = !string.IsNullOrWhiteSpace(value);
    }

    private void ClearComposerAndDraft()
    {
        _composerText = string.Empty;
        _replyToMessageId = null;
        _cacheStore?.SaveDraft(ThreadId, string.Empty, _clock.UtcNowMs());
        IsDraftSaved = false;
        OnPropertyChanged(nameof(ComposerText));
        OnPropertyChanged(nameof(ReplyToMessageId));
    }

    private static ThreadTimelineItemKind ResolveTimelineKind(string kind)
    {
        if (kind == ProtoEnumName.Get(MessageKind.Agent)) return ThreadTimelineItemKind.MessageAgent;
        if (kind == ProtoEnumName.Get(MessageKind.Comment)) return ThreadTimelineItemKind.MessageComment;
        if (kind == ProtoEnumName.Get(MessageKind.System)) return ThreadTimelineItemKind.MessageSystem;
        return ThreadTimelineItemKind.MessagePrompt;
    }

    public void Dispose()
    {
        if (_disposed) return;
        _disposed = true;
        lock (_streamGate)
        {
            _coalesceCts?.Cancel();
            _coalesceCts?.Dispose();
            _coalesceCts = null;
        }
    }
}
