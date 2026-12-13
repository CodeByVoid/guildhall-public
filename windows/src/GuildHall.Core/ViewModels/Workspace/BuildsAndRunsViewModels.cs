// WP-154 pure cross-platform ViewModels for P07 Run detail, P08 Build workspace, and P12 Runs history.
// Features:
// - P07: job history with `ran_on` (`hub`, `node: <name>`, `cloud: <runner>`), "Signed with: <app> · <method> · devinfo <sha7>",
//   V6 Windows signing badges ("Unsigned" / "Test-signed, internal only" / none for local_pfx, R45), artifacts, test summary,
//   and read-only Feishu release approval status + "Open in Feishu" (zero Approve button, R6).
// - P08: live queue panel synced within 1 s for 30+ jobs, route column, dynamic window banner, interactive file tree +
//   unified diff parser, virtualized log streaming, and explicit Terminal Takeover under the branch lock (60 s lease /
//   15 s heartbeat / fencing tokens / branch-lock refusal / audited developer commands).
// - P12: multi-axis filterable & paginated history of Runs + BuildJobs with Cancel own jobs.
// Spec: Dev Plan §4.7, §8.4, §22 WP-154 (parity with WP-143); Master Plan Part 20.0 (R6, R13, R14, R17, R42, R45, R48), Part 22.16.

using System.Collections.Immutable;
using System.Globalization;
using System.Text;
using System.Text.RegularExpressions;
using CommunityToolkit.Mvvm.ComponentModel;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.L10n;
using GuildHall.Core.State.Reducers;
using GuildHall.Core.Stores;

namespace GuildHall.Core.ViewModels.Workspace;

// ============================================================================
// Workspace File Tree & Unified Diff Models (P08 Build Workspace)
// ============================================================================

public enum WorkspaceFileChangeKind
{
    Added,
    Modified,
    Deleted,
    Renamed,
}

public sealed record WorkspaceFileEntry(
    string Path,
    WorkspaceFileChangeKind Change,
    int Additions,
    int Deletions,
    string UnifiedDiff = "")
{
    public static WorkspaceFileChangeKind ParseChange(string? raw) => (raw ?? string.Empty).ToLowerInvariant() switch
    {
        "added" or "a" => WorkspaceFileChangeKind.Added,
        "deleted" or "removed" or "d" => WorkspaceFileChangeKind.Deleted,
        "renamed" or "r" => WorkspaceFileChangeKind.Renamed,
        _ => WorkspaceFileChangeKind.Modified,
    };

    public string BadgeLetter => Change switch
    {
        WorkspaceFileChangeKind.Added => "A",
        WorkspaceFileChangeKind.Deleted => "D",
        WorkspaceFileChangeKind.Renamed => "R",
        _ => "M",
    };

    public StatusChipTone BadgeTone => Change switch
    {
        WorkspaceFileChangeKind.Added => StatusChipTone.Success,
        WorkspaceFileChangeKind.Deleted => StatusChipTone.Critical,
        WorkspaceFileChangeKind.Renamed => StatusChipTone.Brand,
        _ => StatusChipTone.Info,
    };
}

public enum UnifiedDiffLineKind
{
    Header,
    HunkHeader,
    Addition,
    Deletion,
    Context,
}

public sealed record UnifiedDiffLine(
    int Index,
    UnifiedDiffLineKind Kind,
    int? OldLineNumber,
    int? NewLineNumber,
    string Text);

public sealed record FileDiffModel(
    string Path,
    WorkspaceFileChangeKind Change,
    int Additions,
    int Deletions,
    ImmutableArray<UnifiedDiffLine> Lines);

public static partial class UnifiedDiffParser
{
    [GeneratedRegex(@"^@@\s+-(\d+)(?:,\d+)?\s+\+(\d+)(?:,\d+)?\s+@@")]
    private static partial Regex HunkRegex();

    public static FileDiffModel Parse(WorkspaceFileEntry entry)
    {
        ArgumentNullException.ThrowIfNull(entry);
        if (string.IsNullOrWhiteSpace(entry.UnifiedDiff))
        {
            return new FileDiffModel(entry.Path, entry.Change, entry.Additions, entry.Deletions, ImmutableArray<UnifiedDiffLine>.Empty);
        }

        var rawLines = entry.UnifiedDiff.Replace("\r\n", "\n", StringComparison.Ordinal).Split('\n');
        var parsed = ImmutableArray.CreateBuilder<UnifiedDiffLine>(rawLines.Length);
        var oldLine = 1;
        var newLine = 1;
        var adds = 0;
        var dels = 0;

        for (var i = 0; i < rawLines.Length; i++)
        {
            var line = rawLines[i];
            if (line.StartsWith("@@", StringComparison.Ordinal))
            {
                var m = HunkRegex().Match(line);
                if (m.Success)
                {
                    oldLine = int.Parse(m.Groups[1].Value, CultureInfo.InvariantCulture);
                    newLine = int.Parse(m.Groups[2].Value, CultureInfo.InvariantCulture);
                }

                parsed.Add(new UnifiedDiffLine(i, UnifiedDiffLineKind.HunkHeader, null, null, line));
            }
            else if (line.StartsWith("diff --git", StringComparison.Ordinal)
                || line.StartsWith("index ", StringComparison.Ordinal)
                || line.StartsWith("--- ", StringComparison.Ordinal)
                || line.StartsWith("+++ ", StringComparison.Ordinal))
            {
                parsed.Add(new UnifiedDiffLine(i, UnifiedDiffLineKind.Header, null, null, line));
            }
            else if (line.StartsWith('+'))
            {
                adds++;
                parsed.Add(new UnifiedDiffLine(i, UnifiedDiffLineKind.Addition, null, newLine++, line));
            }
            else if (line.StartsWith('-'))
            {
                dels++;
                parsed.Add(new UnifiedDiffLine(i, UnifiedDiffLineKind.Deletion, oldLine++, null, line));
            }
            else
            {
                parsed.Add(new UnifiedDiffLine(i, UnifiedDiffLineKind.Context, oldLine++, newLine++, line));
            }
        }

        return new FileDiffModel(
            entry.Path,
            entry.Change,
            entry.Additions > 0 ? entry.Additions : adds,
            entry.Deletions > 0 ? entry.Deletions : dels,
            parsed.ToImmutable());
    }
}

// ============================================================================
// P07 Run Detail
// ============================================================================

public sealed record RunDetailJobRowModel(
    string Id,
    BuildJobRecord Job,
    string Title,
    string KindLabel,
    string StateLabel,
    StatusChipTone StateTone,
    string StateIconKey,
    string RanOnLabel,
    string RanOnIconKey,
    StatusChipTone RanOnTone,
    int? ExitCode,
    string? ExitCodeLabel,
    StatusChipTone? ExitCodeTone,
    string DurationText,
    BuildSigningDisplayModel Signing,
    ImmutableArray<ArtifactChipModel> Artifacts,
    bool CanRetry,
    bool CanCancel,
    bool IsHeldRelease,
    string? FeishuStatusText,
    string? FeishuActionLabel,
    string? FeishuUrl);

/// <summary>ViewModel for P07 Run detail (WP-154).</summary>
public sealed class RunDetailViewModel : ObservableObject
{
    private readonly IWorkspaceRpcClient _rpc;
    private readonly HubStatusStore _hubStatus;
    private readonly IGuildClock _clock;
    private readonly TimeZoneInfo _timeZone;

    private RunRecord? _run;
    private ImmutableArray<RunStepRecord> _steps = ImmutableArray<RunStepRecord>.Empty;
    private ImmutableArray<SideEffectRecord> _sideEffects = ImmutableArray<SideEffectRecord>.Empty;
    private ImmutableArray<BuildJobRecord> _jobs = ImmutableArray<BuildJobRecord>.Empty;
    private MemberRecord? _currentMember;
    private bool _isLoading;
    private string? _errorMessage;

    public RunDetailViewModel(
        string runId,
        IWorkspaceRpcClient rpc,
        HubStatusStore hubStatus,
        IGuildClock? clock = null,
        TimeZoneInfo? timeZone = null)
    {
        RunId = runId ?? string.Empty;
        _rpc = rpc ?? throw new ArgumentNullException(nameof(rpc));
        _hubStatus = hubStatus ?? throw new ArgumentNullException(nameof(hubStatus));
        _clock = clock ?? hubStatus.Clock;
        _timeZone = timeZone ?? TimeZoneInfo.Local;
    }

    public string RunId { get; }
    public RunRecord? Run => _run;
    public ImmutableArray<RunStepRecord> Steps => _steps;
    public ImmutableArray<SideEffectRecord> SideEffects => _sideEffects;
    public ImmutableArray<BuildJobRecord> Jobs => _jobs;

    public MemberRecord? CurrentMember
    {
        get => _currentMember;
        set => SetProperty(ref _currentMember, value);
    }

    public WorkspaceRoleSet RoleSet => WorkspaceRoleSet.FromMember(_currentMember, _hubStatus.IsAdmin);

    public bool IsLoading
    {
        get => _isLoading;
        private set => SetProperty(ref _isLoading, value);
    }

    public string? ErrorMessage
    {
        get => _errorMessage;
        private set => SetProperty(ref _errorMessage, value);
    }

    public string BackendAndModelText
    {
        get
        {
            if (_run?.Turn is not { } turn) return "—";
            var parts = new[] { turn.Backend, turn.Model, turn.Profile }.Where(static s => !string.IsNullOrWhiteSpace(s));
            var joined = string.Join(" · ", parts);
            return string.IsNullOrEmpty(joined) ? "—" : joined;
        }
    }

    public string CostText => BuildJobPresentation.FormatCostMicro(_run?.CostMicro > 0 ? _run.CostMicro : (_run?.Turn?.CostMicro ?? 0));

    public RunTestSummary? TestSummary => BuildJobPresentation.ParseTestSummary(
        _run?.Summary ?? string.Empty,
        _steps.Select(static s => $"{s.Title} {s.Detail}"),
        _jobs.Select(static j => j.Summary));

    public string GetDurationText(GuildLocale locale, long? nowMs = null)
    {
        var now = nowMs ?? _clock.UtcNowMs();
        var start = _run?.StartedAt ?? _run?.Turn?.StartedAt;
        var end = _run?.EndedAt ?? _run?.Turn?.EndedAt;
        return BuildJobPresentation.FormatDuration(start, end, now, locale);
    }

    public void SeedData(
        RunRecord? run = null,
        IEnumerable<RunStepRecord>? steps = null,
        IEnumerable<SideEffectRecord>? sideEffects = null,
        IEnumerable<BuildJobRecord>? jobs = null)
    {
        if (run is not null) _run = run;
        if (steps is not null) _steps = steps.ToImmutableArray();
        if (sideEffects is not null) _sideEffects = sideEffects.ToImmutableArray();
        if (jobs is not null) _jobs = jobs.ToImmutableArray();
        OnPropertyChanged(string.Empty);
    }

    public IReadOnlyList<RunDetailJobRowModel> GetJobRows(GuildLocale locale, long? nowMs = null)
    {
        var now = nowMs ?? _clock.UtcNowMs();
        var window = _hubStatus.CurrentStatus?.Window;
        var memberId = _currentMember?.Id ?? string.Empty;
        var roleSet = RoleSet;

        return _jobs.OrderBy(static j => j.EnqueuedAt).ThenBy(static j => j.Id, StringComparer.Ordinal).Select(job =>
        {
            var st = BuildJobPresentation.GetStateMetadata(job.State, locale);
            var ranOn = BuildJobPresentation.GetRanOnDisplay(job, window, locale, _timeZone);
            var signing = BuildJobPresentation.GetSigningModel(job, locale);
            var kind = BuildJobPresentation.GetKindLabel(job.Kind);
            var title = !string.IsNullOrWhiteSpace(job.Title) ? job.Title : $"{kind} · {job.Id}";
            var duration = BuildJobPresentation.FormatDuration(job.StartedAt, job.EndedAt, now, locale);

            string? exitLabel = null;
            StatusChipTone? exitTone = null;
            if (job.ExitCode.HasValue)
            {
                exitLabel = WorkspaceL10n.Format(locale, "win.builds.runDetail.exitCode", ("code", job.ExitCode.Value));
                exitTone = job.ExitCode.Value == 0 ? StatusChipTone.Success : StatusChipTone.Critical;
            }

            var artifacts = job.Artifacts.Select(a => new ArtifactChipModel(
                Name: a.Name,
                FormattedSize: BuildJobPresentation.FormatBinaryBytes(a.SizeBytes),
                ShortSha: a.Sha256.Length > 12 ? a.Sha256[..12] : a.Sha256,
                RetentionClass: a.RetentionClass,
                JobId: job.Id)).ToImmutableArray();

            var isActive = BuildJobPresentation.IsActiveState(job.State);
            var isHeld = job.State == ProtoEnumName.Get(JobState.Held);
            var canCancel = isActive && (roleSet.IsLeadOrHigher || string.IsNullOrEmpty(memberId) || job.InitiatorId == memberId);
            var canRetry = !isActive && job.State != ProtoEnumName.Get(JobState.Replaced);

            // R6 invariant: Held release jobs show Feishu status + "Open in Feishu" ONLY (ZERO Approve button).
            string? feishuStatus = isHeld ? WorkspaceL10n.Format(locale, "win.builds.feishuSignoff.status", ("state", "pending")) : null;
            string? feishuAction = isHeld ? WorkspaceL10n.Format(locale, "win.thread.openInFeishu") : null;
            string? feishuUrl = isHeld ? $"https://applink.feishu.cn/client/approval/detail?job_id={Uri.EscapeDataString(job.Id)}" : null;

            return new RunDetailJobRowModel(
                Id: job.Id,
                Job: job,
                Title: title,
                KindLabel: kind,
                StateLabel: st.Label,
                StateTone: st.Tone,
                StateIconKey: st.IconKey,
                RanOnLabel: ranOn.Label,
                RanOnIconKey: ranOn.IconKey,
                RanOnTone: ranOn.Tone,
                ExitCode: job.ExitCode,
                ExitCodeLabel: exitLabel,
                ExitCodeTone: exitTone,
                DurationText: duration,
                Signing: signing,
                Artifacts: artifacts,
                CanRetry: canRetry,
                CanCancel: canCancel,
                IsHeldRelease: isHeld,
                FeishuStatusText: feishuStatus,
                FeishuActionLabel: feishuAction,
                FeishuUrl: feishuUrl);
        }).ToArray();
    }

    /// <summary>Exact list of action button labels rendered for a job row (enforces R6 zero-Approve invariant).</summary>
    public IReadOnlyList<string> GetActionButtonTitles(RunDetailJobRowModel row, GuildLocale locale)
    {
        var titles = new List<string>();
        if (!string.IsNullOrEmpty(row.FeishuActionLabel)) titles.Add(row.FeishuActionLabel);
        if (row.CanRetry) titles.Add(WorkspaceL10n.Format(locale, "win.builds.runDetail.retryJob"));
        if (row.CanCancel) titles.Add(WorkspaceL10n.Format(locale, "win.builds.runDetail.cancelJob"));
        if (!row.Artifacts.IsEmpty) titles.Add(WorkspaceL10n.Format(locale, "win.builds.runDetail.downloadArtifact"));
        titles.Add(WorkspaceL10n.Format(locale, "win.builds.runDetail.openWorkspace"));
        return titles;
    }

    public async Task LoadAsync(CancellationToken ct = default)
    {
        if (string.IsNullOrWhiteSpace(RunId)) return;
        IsLoading = true;
        ErrorMessage = null;
        try
        {
            var run = await _rpc.GetRunAsync(RunId, ct).ConfigureAwait(false);
            var steps = await _rpc.GetRunStepsAsync(RunId, ct).ConfigureAwait(false);
            var sideEffects = await _rpc.ListSideEffectsAsync(runId: RunId, threadId: run.ThreadId, ct: ct).ConfigureAwait(false);
            var (allJobs, _) = await _rpc.ListQueueAsync(projectId: run.ProjectId, includeRecent: true, ct: ct).ConfigureAwait(false);

            var stepJobIds = new HashSet<string>(steps.Where(static s => s.Kind == "build_job" && !string.IsNullOrEmpty(s.RefId)).Select(static s => s.RefId), StringComparer.Ordinal);
            var turnId = run.Turn?.Id ?? (run.Kind == ProtoEnumName.Get(RunKind.Turn) ? run.RefId : string.Empty);
            var matchedJobs = allJobs.Where(j =>
                stepJobIds.Contains(j.Id)
                || (!string.IsNullOrEmpty(turnId) && j.TurnId == turnId)
                || (!string.IsNullOrEmpty(run.ThreadId) && j.ThreadId == run.ThreadId)).ToImmutableArray();

            _run = run;
            _steps = steps.ToImmutableArray();
            _sideEffects = sideEffects.ToImmutableArray();
            _jobs = matchedJobs;
            OnPropertyChanged(string.Empty);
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

    public async Task<BuildJobRecord?> RetryJobAsync(string jobId, CancellationToken ct = default)
    {
        ErrorMessage = null;
        try
        {
            var retried = await _rpc.RetryJobAsync(jobId, ct).ConfigureAwait(false);
            _jobs = ProtoConverters.Upsert(_jobs, retried, j => j.Id == retried.Id);
            OnPropertyChanged(nameof(Jobs));
            return retried;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return null;
        }
    }

    public async Task<BuildJobRecord?> CancelJobAsync(string jobId, CancellationToken ct = default)
    {
        ErrorMessage = null;
        try
        {
            var cancelled = await _rpc.CancelJobAsync(jobId, ct: ct).ConfigureAwait(false);
            _jobs = ProtoConverters.Upsert(_jobs, cancelled, j => j.Id == cancelled.Id);
            OnPropertyChanged(nameof(Jobs));
            return cancelled;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return null;
        }
    }
}

// ============================================================================
// P08 Build Workspace
// ============================================================================

public enum BuildWorkspaceCenterMode
{
    Split,
    DiffOnly,
    TerminalOnly,
}

public sealed record BuildQueuePanelRowModel(
    string Id,
    BuildJobRecord Job,
    string Title,
    string ProjectName,
    string ThreadDisplayLabel,
    string InitiatorLabel,
    string KindLabel,
    string PriorityLabel,
    string StateLabel,
    StatusChipTone StateTone,
    string StateIconKey,
    bool IsRunning,
    int? Position,
    string? PositionBadge,
    string? EtaText,
    string RouteLabel,
    string RouteIconKey,
    StatusChipTone RouteTone,
    string? WindowWaitText,
    string? ManualWindowAttribution,
    bool NeedsSigning,
    bool CanCancel,
    bool CanRetry,
    bool CanAdjustPriority);

/// <summary>
/// ViewModel for P08 Build workspace (WP-154):
/// live 30+ job queue sync, route labels, unified diff + file list, virtualized log buffer,
/// and audited Terminal Takeover under branch lock (60 s lease / 15 s heartbeat / fencing tokens).
/// </summary>
public sealed class BuildWorkspaceViewModel : ObservableObject
{
    private readonly IWorkspaceRpcClient _rpc;
    private readonly HubStatusStore _hubStatus;
    private readonly IGuildClock _clock;
    private readonly TimeZoneInfo _timeZone;

    private BuildqState _buildqState = BuildqState.Initial();
    private JobTopicState _selectedJobTopic = JobTopicState.Initial("job:");
    private readonly VirtualizedLogBuffer _terminalLog = new(maxLines: 6_000);
    private ImmutableArray<ProjectRecord> _projects = ImmutableArray<ProjectRecord>.Empty;
    private ImmutableArray<ThreadRecord> _knownThreads = ImmutableArray<ThreadRecord>.Empty;
    private ImmutableArray<WorkspaceFileEntry> _files = ImmutableArray<WorkspaceFileEntry>.Empty;
    private ImmutableArray<WorkspaceBranchLock> _branchLocks = ImmutableArray<WorkspaceBranchLock>.Empty;
    private ImmutableArray<TakeoverAuditEntry> _takeoverAuditEntries = ImmutableArray<TakeoverAuditEntry>.Empty;

    private MemberRecord? _currentMember;
    private string? _selectedJobId;
    private string? _selectedFilePath;
    private string _fileFilterQuery = string.Empty;
    private BuildWorkspaceCenterMode _centerMode = BuildWorkspaceCenterMode.Split;
    private TakeoverLease? _activeTakeoverLease;
    private string _takeoverCommandInput = string.Empty;
    private string _lockResourceOverride = string.Empty;
    private bool _isLoading;
    private bool _isExecutingTakeover;
    private string? _errorMessage;
    private string? _takeoverErrorMessage;

    public BuildWorkspaceViewModel(
        IWorkspaceRpcClient rpc,
        HubStatusStore hubStatus,
        string? initialJobId = null,
        IGuildClock? clock = null,
        TimeZoneInfo? timeZone = null)
    {
        _rpc = rpc ?? throw new ArgumentNullException(nameof(rpc));
        _hubStatus = hubStatus ?? throw new ArgumentNullException(nameof(hubStatus));
        _selectedJobId = initialJobId;
        _clock = clock ?? hubStatus.Clock;
        _timeZone = timeZone ?? TimeZoneInfo.Local;
    }

    public BuildqState BuildqState => _buildqState;
    public VirtualizedLogBuffer TerminalLog => _terminalLog;
    public ImmutableArray<WorkspaceBranchLock> BranchLocks => _branchLocks;
    public ImmutableArray<TakeoverAuditEntry> TakeoverAuditEntries => _takeoverAuditEntries;

    public MemberRecord? CurrentMember
    {
        get => _currentMember;
        set
        {
            if (SetProperty(ref _currentMember, value))
            {
                OnPropertyChanged(nameof(RoleSet));
                OnPropertyChanged(nameof(CanInitiateTakeover));
                OnPropertyChanged(nameof(CanAdjustPriority));
                OnPropertyChanged(nameof(CanPauseResumeQueue));
            }
        }
    }

    public WorkspaceRoleSet RoleSet => WorkspaceRoleSet.FromMember(_currentMember, _hubStatus.IsAdmin);
    public bool CanInitiateTakeover => RoleSet.IsDeveloperOrHigher;
    public bool CanAdjustPriority => RoleSet.IsLeadOrHigher;
    public bool CanPauseResumeQueue => RoleSet.IsAdmin;
    public bool IsQueuePaused => _buildqState.Status?.Paused == true;

    public string? SelectedJobId
    {
        get => _selectedJobId;
        set
        {
            if (SetProperty(ref _selectedJobId, value))
            {
                OnPropertyChanged(nameof(SelectedJob));
                OnPropertyChanged(nameof(LockResource));
            }
        }
    }

    public BuildJobRecord? SelectedJob
    {
        get
        {
            if (!string.IsNullOrEmpty(_selectedJobId))
            {
                if (_selectedJobTopic.Job is not null && _selectedJobTopic.Job.Id == _selectedJobId)
                    return _selectedJobTopic.Job;
                var match = _buildqState.Jobs.FirstOrDefault(j => j.Id == _selectedJobId);
                if (match is not null) return match;
            }

            return _buildqState.Jobs.FirstOrDefault(j => j.State == ProtoEnumName.Get(JobState.Running))
                ?? _buildqState.Jobs.FirstOrDefault();
        }
    }

    public string LockResource
    {
        get
        {
            if (!string.IsNullOrWhiteSpace(_lockResourceOverride)) return _lockResourceOverride;
            var job = SelectedJob;
            if (job is not null && !string.IsNullOrEmpty(job.ThreadId))
            {
                var thr = _knownThreads.FirstOrDefault(t => t.Id == job.ThreadId);
                if (thr is not null && !string.IsNullOrEmpty(thr.RepositoryId) && !string.IsNullOrEmpty(thr.Branch))
                {
                    return $"{thr.RepositoryId}:{thr.Branch}";
                }
            }

            return job is not null && !string.IsNullOrEmpty(job.Id) ? $"job:{job.Id}" : "repo:main";
        }
        set => SetProperty(ref _lockResourceOverride, value);
    }

    public WorkspaceBranchLock? CurrentResourceLock
    {
        get
        {
            var now = _clock.UtcNowMs();
            var res = LockResource;
            return _branchLocks.FirstOrDefault(l =>
                string.Equals(l.Resource, res, StringComparison.Ordinal)
                && !l.Expired
                && (l.LeaseExpiresAt == 0 || now < l.LeaseExpiresAt));
        }
    }

    public TakeoverLease? ActiveTakeoverLease
    {
        get => _activeTakeoverLease;
        private set
        {
            if (SetProperty(ref _activeTakeoverLease, value))
            {
                OnPropertyChanged(nameof(IsTakeoverActive));
            }
        }
    }

    public bool IsTakeoverActive => _activeTakeoverLease is not null;

    public string TakeoverCommandInput
    {
        get => _takeoverCommandInput;
        set => SetProperty(ref _takeoverCommandInput, value);
    }

    public string? SelectedFilePath
    {
        get => _selectedFilePath;
        set
        {
            if (SetProperty(ref _selectedFilePath, value))
            {
                OnPropertyChanged(nameof(SelectedFileDiff));
            }
        }
    }

    public string FileFilterQuery
    {
        get => _fileFilterQuery;
        set
        {
            if (SetProperty(ref _fileFilterQuery, value))
            {
                OnPropertyChanged(nameof(FilteredFiles));
            }
        }
    }

    public BuildWorkspaceCenterMode CenterMode
    {
        get => _centerMode;
        set => SetProperty(ref _centerMode, value);
    }

    public bool IsLoading
    {
        get => _isLoading;
        private set => SetProperty(ref _isLoading, value);
    }

    public bool IsExecutingTakeover
    {
        get => _isExecutingTakeover;
        private set => SetProperty(ref _isExecutingTakeover, value);
    }

    public string? ErrorMessage
    {
        get => _errorMessage;
        private set => SetProperty(ref _errorMessage, value);
    }

    public string? TakeoverErrorMessage
    {
        get => _takeoverErrorMessage;
        private set => SetProperty(ref _takeoverErrorMessage, value);
    }

    public IReadOnlyList<WorkspaceFileEntry> FilteredFiles
    {
        get
        {
            var q = _fileFilterQuery.Trim();
            return string.IsNullOrEmpty(q)
                ? _files
                : _files.Where(f => f.Path.Contains(q, StringComparison.OrdinalIgnoreCase)).ToArray();
        }
    }

    public FileDiffModel? SelectedFileDiff
    {
        get
        {
            var entry = !string.IsNullOrEmpty(_selectedFilePath)
                ? _files.FirstOrDefault(f => f.Path == _selectedFilePath)
                : _files.FirstOrDefault();
            return entry is not null ? UnifiedDiffParser.Parse(entry) : null;
        }
    }

    public void SeedContext(
        IEnumerable<ProjectRecord>? projects = null,
        IEnumerable<ThreadRecord>? threads = null,
        IEnumerable<WorkspaceFileEntry>? files = null)
    {
        if (projects is not null) _projects = projects.ToImmutableArray();
        if (threads is not null) _knownThreads = threads.ToImmutableArray();
        if (files is not null)
        {
            _files = files.ToImmutableArray();
            if (string.IsNullOrEmpty(_selectedFilePath))
            {
                _selectedFilePath = _files.FirstOrDefault()?.Path;
            }
        }

        OnPropertyChanged(string.Empty);
    }

    /// <summary>Reduces live <c>buildq</c> and <c>job:&lt;id&gt;</c> stream frames instantaneously (&lt; 1 s for 30+ jobs).</summary>
    public void ApplyServerFrame(ServerFrame frame)
    {
        ArgumentNullException.ThrowIfNull(frame);

        var nextQueue = BuildQueueReducer.Reduce(_buildqState, frame);
        if (!ReferenceEquals(nextQueue, _buildqState) && nextQueue.LastOutcome is ReducerOutcome.Snapshot or ReducerOutcome.Applied)
        {
            _buildqState = nextQueue;
            OnPropertyChanged(nameof(BuildqState));
            OnPropertyChanged(nameof(SelectedJob));
            OnPropertyChanged(nameof(IsQueuePaused));
        }

        var jobTopic = SelectedJob is { } j ? $"job:{j.Id}" : _selectedJobTopic.Topic;
        if (_selectedJobTopic.Topic != jobTopic)
        {
            _selectedJobTopic = JobTopicState.Initial(jobTopic);
        }

        var nextJob = JobReducer.Reduce(_selectedJobTopic, frame);
        if (!ReferenceEquals(nextJob, _selectedJobTopic) && nextJob.LastOutcome is ReducerOutcome.Snapshot or ReducerOutcome.Applied)
        {
            var prevBytes = string.IsNullOrEmpty(_selectedJobTopic.LogTailBase64) ? 0 : Convert.FromBase64String(_selectedJobTopic.LogTailBase64).Length;
            _selectedJobTopic = nextJob;
            if (!string.IsNullOrEmpty(nextJob.LogTailBase64))
            {
                var all = Convert.FromBase64String(nextJob.LogTailBase64);
                if (all.Length > prevBytes)
                {
                    var delta = Encoding.UTF8.GetString(all, prevBytes, all.Length - prevBytes);
                    _terminalLog.AppendChunk(delta);
                }
            }

            OnPropertyChanged(nameof(SelectedJob));
            OnPropertyChanged(nameof(TerminalLog));
        }

        if (frame.FrameCase is ServerFrame.FrameOneofCase.HubStatus or ServerFrame.FrameOneofCase.Welcome)
        {
            _hubStatus.ApplyServerFrame(frame);
        }
    }

    /// <summary>Returns all active queue jobs strictly in server order (running/preparing first, then Position #1..#30+).</summary>
    public IReadOnlyList<BuildQueuePanelRowModel> GetLiveQueueRows(GuildLocale locale, long? nowMs = null)
    {
        var now = nowMs ?? _clock.UtcNowMs();
        var active = _buildqState.Jobs.Where(j => BuildJobPresentation.IsActiveState(j.State));
        var sorted = active
            .OrderByDescending(j => BuildJobPresentation.IsRunningOrPreparing(j.State))
            .ThenBy(j => !BuildJobPresentation.IsRunningOrPreparing(j.State) && j.Position > 0 ? j.Position : int.MaxValue)
            .ThenBy(j => BuildJobPresentation.GetPriorityRank(j.Priority))
            .ThenBy(static j => j.EnqueuedAt)
            .ThenBy(static j => j.Id, StringComparer.Ordinal);

        return sorted.Select(j => BuildQueueRow(j, locale, now)).ToArray();
    }

    public WorkspaceWindowBannerModel? GetWindowBanner(GuildLocale locale, long? nowMs = null)
    {
        var window = _hubStatus.CurrentStatus?.Window;
        if (window is null || !window.Enabled) return null;

        var now = nowMs ?? _clock.UtcNowMs();
        var hasWaitingHeavy = _buildqState.Jobs.Any(j => BuildJobPresentation.IsActiveState(j.State) && BuildJobPresentation.IsWindowWaiting(j));
        if (!window.Active && !window.Manual && !hasWaitingHeavy && !_hubStatus.ShouldShowWindowBanner(now))
        {
            return null;
        }

        var start = BuildJobPresentation.ResolveWindowStart(window, locale, _timeZone) ?? string.Empty;
        var end = BuildJobPresentation.ResolveWindowEnd(window, locale, _timeZone) ?? string.Empty;
        var countdownSec = _hubStatus.GetWindowCountdownSeconds(now);
        var countdown = countdownSec.HasValue ? GuildL10n.Shared.FormatCountdown(countdownSec.Value, locale) : string.Empty;
        var headline = window.Active
            ? WorkspaceL10n.Format(locale, "window.banner.during", ("end", end))
            : WorkspaceL10n.Format(locale, "window.banner.before", ("start", start), ("countdown", countdown));

        return new WorkspaceWindowBannerModel(
            IsActive: window.Active,
            IsManual: window.Manual || _buildqState.Status?.ManualWindow is not null,
            StartTime: start,
            EndTime: end,
            CountdownText: countdown,
            HeadlineText: headline,
            ScheduleRangeText: (!string.IsNullOrEmpty(start) && !string.IsNullOrEmpty(end))
                ? WorkspaceL10n.Format(locale, "win.home.window.scheduleRange", ("start", start), ("end", end))
                : null,
            CountdownBadgeText: !string.IsNullOrEmpty(countdown) ? countdown : null,
            StartedByAttribution: BuildJobPresentation.FormatManualWindowAttribution(null, _buildqState.Status?.ManualWindow, window, locale, _timeZone),
            Tone: window.Active ? StatusChipTone.Brand : StatusChipTone.Warning);
    }

    public async Task LoadWorkspaceAsync(CancellationToken ct = default)
    {
        IsLoading = true;
        ErrorMessage = null;
        try
        {
            var (jobs, status) = await _rpc.ListQueueAsync(includeRecent: true, ct: ct).ConfigureAwait(false);
            _buildqState = _buildqState with
            {
                Jobs = jobs.ToImmutableArray(),
                Status = status ?? _buildqState.Status,
            };

            if (string.IsNullOrEmpty(_selectedJobId))
            {
                _selectedJobId = _buildqState.Jobs.FirstOrDefault(j => j.State == ProtoEnumName.Get(JobState.Running))?.Id
                    ?? _buildqState.Jobs.FirstOrDefault()?.Id;
            }

            if (!string.IsNullOrEmpty(_selectedJobId))
            {
                var logChunk = await _rpc.GetJobLogAsync(_selectedJobId, 0, 131_072, ct).ConfigureAwait(false);
                if (logChunk.Data.Length > 0)
                {
                    _terminalLog.Clear();
                    _terminalLog.AppendChunk(Encoding.UTF8.GetString(logChunk.Data));
                }
            }

            var locks = await _rpc.ListLocksAsync(ct).ConfigureAwait(false);
            _branchLocks = locks.ToImmutableArray();
            var audit = await _rpc.ListTakeoverAuditEntriesAsync(LockResource, ct).ConfigureAwait(false);
            _takeoverAuditEntries = audit.ToImmutableArray();
            OnPropertyChanged(string.Empty);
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

    // ---- Terminal Takeover Under Branch Lock (Lease 60s / Heartbeat 15s / Fencing Tokens / Audit) ----

    public async Task<bool> RequestTakeoverAsync(GuildLocale locale = GuildLocale.En, CancellationToken ct = default)
    {
        TakeoverErrorMessage = null;
        if (!CanInitiateTakeover || string.IsNullOrWhiteSpace(_currentMember?.Id))
        {
            TakeoverErrorMessage = WorkspaceL10n.Format(locale, "win.builds.workspace.takeover.requiresDeveloper");
            return false;
        }

        var devId = _currentMember.Id;
        var devName = string.IsNullOrWhiteSpace(_currentMember.Name) ? devId : _currentMember.Name;
        var resource = LockResource;

        IsExecutingTakeover = true;
        try
        {
            var lease = await _rpc.AcquireTerminalTakeoverAsync(resource, SelectedJob?.ThreadId ?? string.Empty, devId, devName, ct).ConfigureAwait(false);
            ActiveTakeoverLease = lease;
            _branchLocks = (await _rpc.ListLocksAsync(ct).ConfigureAwait(false)).ToImmutableArray();
            _takeoverAuditEntries = (await _rpc.ListTakeoverAuditEntriesAsync(resource, ct).ConfigureAwait(false)).ToImmutableArray();
            _terminalLog.AppendLine($"# [takeover acquired on {resource} · fence #{lease.FencingToken} · actor {devName} ({devId})]");
            OnPropertyChanged(nameof(BranchLocks));
            OnPropertyChanged(nameof(CurrentResourceLock));
            OnPropertyChanged(nameof(TakeoverAuditEntries));
            OnPropertyChanged(nameof(TerminalLog));
            return true;
        }
        catch (GuildRpcException ex) when (ex.Reason == GuildErrorReason.LockHeld)
        {
            ActiveTakeoverLease = null;
            _branchLocks = (await _rpc.ListLocksAsync(ct).ConfigureAwait(false)).ToImmutableArray();
            var holder = CurrentResourceLock is { } lk
                ? (!string.IsNullOrEmpty(lk.HolderTurnId) ? lk.HolderTurnId : lk.HolderMemberName)
                : ex.Message;
            TakeoverErrorMessage = WorkspaceL10n.Format(
                locale,
                "win.builds.workspace.takeover.lockHeldError",
                ("resource", resource),
                ("holder", holder));
            return false;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ActiveTakeoverLease = null;
            TakeoverErrorMessage = ex.Message;
            return false;
        }
        finally
        {
            IsExecutingTakeover = false;
        }
    }

    public async Task<TakeoverCommandResult?> SendTakeoverCommandAsync(
        string? explicitCommand = null,
        GuildLocale locale = GuildLocale.En,
        CancellationToken ct = default)
    {
        TakeoverErrorMessage = null;
        var trimmed = (explicitCommand ?? _takeoverCommandInput ?? string.Empty).Trim();
        if (string.IsNullOrEmpty(trimmed)) return null;

        if (_activeTakeoverLease is not { } lease)
        {
            TakeoverErrorMessage = WorkspaceL10n.Format(locale, "win.builds.workspace.takeover.noActiveLockError");
            return null;
        }

        IsExecutingTakeover = true;
        try
        {
            var result = await _rpc.ExecuteTakeoverCommandAsync(
                lease,
                trimmed,
                SelectedJob?.ProjectId ?? string.Empty,
                SelectedJob?.ThreadId ?? string.Empty,
                SelectedJob?.CwdRel ?? string.Empty,
                ct).ConfigureAwait(false);

            if (explicitCommand is null) TakeoverCommandInput = string.Empty;
            _terminalLog.AppendLine($"$ {result.Command}");
            if (!string.IsNullOrWhiteSpace(result.Output)) _terminalLog.AppendChunk(result.Output.TrimEnd() + "\n");
            if (result.ExitCode != 0) _terminalLog.AppendLine($"[exit {result.ExitCode}]");

            _takeoverAuditEntries = (await _rpc.ListTakeoverAuditEntriesAsync(lease.Resource, ct).ConfigureAwait(false)).ToImmutableArray();
            OnPropertyChanged(nameof(TakeoverAuditEntries));
            OnPropertyChanged(nameof(TerminalLog));
            return result;
        }
        catch (GuildRpcException ex) when (ex.Reason is GuildErrorReason.LockHeld or GuildErrorReason.StaleFencingToken)
        {
            ActiveTakeoverLease = null;
            _branchLocks = (await _rpc.ListLocksAsync(ct).ConfigureAwait(false)).ToImmutableArray();
            TakeoverErrorMessage = WorkspaceL10n.Format(
                locale,
                "win.builds.workspace.takeover.lockHeldError",
                ("resource", lease.Resource),
                ("holder", ex.Message));
            return null;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            TakeoverErrorMessage = ex.Message;
            return null;
        }
        finally
        {
            IsExecutingTakeover = false;
        }
    }

    public async Task ReleaseTakeoverAsync(CancellationToken ct = default)
    {
        if (_activeTakeoverLease is not { } lease) return;
        ActiveTakeoverLease = null;
        await _rpc.ReleaseTerminalTakeoverAsync(lease, ct).ConfigureAwait(false);
        _branchLocks = (await _rpc.ListLocksAsync(ct).ConfigureAwait(false)).ToImmutableArray();
        _terminalLog.AppendLine($"# [takeover released on {lease.Resource} · fence #{lease.FencingToken}]");
        OnPropertyChanged(nameof(BranchLocks));
        OnPropertyChanged(nameof(CurrentResourceLock));
        OnPropertyChanged(nameof(TerminalLog));
    }

    // ---- Queue Actions ----

    public async Task<BuildJobRecord?> SetPriorityAsync(string jobId, JobPriority priority, CancellationToken ct = default)
    {
        if (!CanAdjustPriority) return null;
        var updated = await _rpc.SetJobPriorityAsync(jobId, priority, ct).ConfigureAwait(false);
        _buildqState = _buildqState with { Jobs = ProtoConverters.Upsert(_buildqState.Jobs, updated, j => j.Id == updated.Id) };
        OnPropertyChanged(nameof(BuildqState));
        return updated;
    }

    public async Task<QueueStatusState?> PauseQueueAsync(string reason = "", CancellationToken ct = default)
    {
        if (!CanPauseResumeQueue) return null;
        var status = await _rpc.PauseQueueAsync(reason, ct).ConfigureAwait(false);
        _buildqState = _buildqState with { Status = status };
        OnPropertyChanged(nameof(BuildqState));
        OnPropertyChanged(nameof(IsQueuePaused));
        return status;
    }

    public async Task<QueueStatusState?> ResumeQueueAsync(CancellationToken ct = default)
    {
        if (!CanPauseResumeQueue) return null;
        var status = await _rpc.ResumeQueueAsync(ct).ConfigureAwait(false);
        _buildqState = _buildqState with { Status = status };
        OnPropertyChanged(nameof(BuildqState));
        OnPropertyChanged(nameof(IsQueuePaused));
        return status;
    }

    public async Task<BuildJobRecord?> CancelJobAsync(string jobId, string reason = "", CancellationToken ct = default)
    {
        var cancelled = await _rpc.CancelJobAsync(jobId, reason, ct).ConfigureAwait(false);
        _buildqState = _buildqState with { Jobs = ProtoConverters.Upsert(_buildqState.Jobs, cancelled, j => j.Id == cancelled.Id) };
        OnPropertyChanged(nameof(BuildqState));
        return cancelled;
    }

    public async Task<BuildJobRecord?> RetryJobAsync(string jobId, CancellationToken ct = default)
    {
        var retried = await _rpc.RetryJobAsync(jobId, ct).ConfigureAwait(false);
        _buildqState = _buildqState with { Jobs = ProtoConverters.Upsert(_buildqState.Jobs, retried, j => j.Id == retried.Id) };
        OnPropertyChanged(nameof(BuildqState));
        return retried;
    }

    private BuildQueuePanelRowModel BuildQueueRow(BuildJobRecord job, GuildLocale locale, long nowMs)
    {
        var window = _hubStatus.CurrentStatus?.Window;
        var st = BuildJobPresentation.GetStateMetadata(job.State, locale);
        var route = BuildJobPresentation.GetQueueRouteDisplay(job, window, locale, _timeZone);
        var projName = _projects.FirstOrDefault(p => p.Id == job.ProjectId)?.Name ?? (string.IsNullOrEmpty(job.ProjectId) ? "—" : job.ProjectId);
        var threadLabel = ResolveThreadLabel(job.ThreadId, locale);
        var kind = BuildJobPresentation.GetKindLabel(job.Kind);
        var title = !string.IsNullOrWhiteSpace(job.Title) ? job.Title : $"{kind} · {projName}";
        var isRunning = BuildJobPresentation.IsRunningOrPreparing(job.State);
        var isQueued = BuildJobPresentation.IsQueuedOrHeldState(job.State);
        int? pos = isQueued && job.Position > 0 ? job.Position : null;
        var memberId = _currentMember?.Id ?? string.Empty;
        var isActive = BuildJobPresentation.IsActiveState(job.State);

        return new BuildQueuePanelRowModel(
            Id: job.Id,
            Job: job,
            Title: title,
            ProjectName: projName,
            ThreadDisplayLabel: threadLabel,
            InitiatorLabel: string.IsNullOrEmpty(job.InitiatorId) ? "—" : job.InitiatorId,
            KindLabel: kind,
            PriorityLabel: BuildJobPresentation.GetPriorityLabel(job.Priority, locale),
            StateLabel: st.Label,
            StateTone: st.Tone,
            StateIconKey: st.IconKey,
            IsRunning: isRunning,
            Position: pos,
            PositionBadge: pos.HasValue ? WorkspaceL10n.Format(locale, "win.home.myJobs.positionBadge", ("n", pos.Value)) : null,
            EtaText: BuildJobPresentation.FormatEtaDisplayText(job, locale, nowMs, _timeZone),
            RouteLabel: route.Label,
            RouteIconKey: route.IconKey,
            RouteTone: route.Tone,
            WindowWaitText: route.WindowWaitText,
            ManualWindowAttribution: (BuildJobPresentation.IsHeavyJob(job) || job.ManualWindow is not null || window is { Manual: true })
                ? BuildJobPresentation.FormatManualWindowAttribution(job.ManualWindow, _buildqState.Status?.ManualWindow, window, locale, _timeZone)
                : null,
            NeedsSigning: job.NeedsSigning,
            CanCancel: isActive && (RoleSet.IsLeadOrHigher || (!string.IsNullOrEmpty(memberId) && job.InitiatorId == memberId)),
            CanRetry: !isActive && job.State != ProtoEnumName.Get(JobState.Replaced),
            CanAdjustPriority: CanAdjustPriority && isQueued);
    }

    private string ResolveThreadLabel(string threadId, GuildLocale locale)
    {
        if (string.IsNullOrEmpty(threadId)) return "—";
        var viewerId = _currentMember?.Id ?? string.Empty;
        var thr = _knownThreads.FirstOrDefault(t => t.Id == threadId);
        if (thr is not null)
        {
            if (thr.Visibility == ProtoEnumName.Get(ThreadVisibility.Private) && !string.IsNullOrEmpty(viewerId) && thr.CreatorId != viewerId)
            {
                return WorkspaceL10n.Format(locale, "build.workspace.privateThread");
            }

            return string.IsNullOrWhiteSpace(thr.Title) ? thr.Id : thr.Title;
        }

        return threadId;
    }
}

// ============================================================================
// P12 Runs History
// ============================================================================

public enum RunsHistorySourceKind
{
    Run,
    BuildJob,
}

public sealed record RunsHistoryRowModel(
    string Id,
    RunsHistorySourceKind Source,
    string? RunId,
    string? JobId,
    string? ThreadId,
    string ProjectId,
    string ProjectName,
    string Title,
    string Summary,
    string NormalizedKind,
    string KindLabel,
    string NormalizedState,
    string StateLabel,
    StatusChipTone StateTone,
    string StateIconKey,
    BuildRouteFilter? RouteCategory,
    string RouteLabel,
    string RouteIconKey,
    StatusChipTone RouteTone,
    string InitiatorId,
    long StartedAt,
    string DurationText,
    string? CostText,
    BuildSigningDisplayModel? Signing,
    bool CanCancelOwnJob,
    string SearchHaystack);

/// <summary>ViewModel for P12 Runs history: multi-axis filters, pagination, and Cancel own jobs.</summary>
public sealed class RunsHistoryViewModel : ObservableObject
{
    private readonly IWorkspaceRpcClient _rpc;
    private readonly HubStatusStore _hubStatus;
    private readonly IGuildClock _clock;
    private readonly TimeZoneInfo _timeZone;

    private ImmutableArray<ProjectRecord> _projects = ImmutableArray<ProjectRecord>.Empty;
    private ImmutableArray<RunRecord> _runs = ImmutableArray<RunRecord>.Empty;
    private ImmutableArray<BuildJobRecord> _jobs = ImmutableArray<BuildJobRecord>.Empty;
    private MemberRecord? _currentMember;

    private string _searchQuery = string.Empty;
    private string? _selectedProjectId;
    private string? _selectedKind;
    private string? _selectedState;
    private BuildRouteFilter? _selectedRoute;
    private string? _selectedInitiatorId;
    private int _pageSize = 25;
    private int _currentPage = 1;
    private bool _isLoading;
    private string? _errorMessage;

    public RunsHistoryViewModel(
        IWorkspaceRpcClient rpc,
        HubStatusStore hubStatus,
        IGuildClock? clock = null,
        TimeZoneInfo? timeZone = null)
    {
        _rpc = rpc ?? throw new ArgumentNullException(nameof(rpc));
        _hubStatus = hubStatus ?? throw new ArgumentNullException(nameof(hubStatus));
        _clock = clock ?? hubStatus.Clock;
        _timeZone = timeZone ?? TimeZoneInfo.Local;
    }

    public MemberRecord? CurrentMember
    {
        get => _currentMember;
        set => SetProperty(ref _currentMember, value);
    }

    public WorkspaceRoleSet RoleSet => WorkspaceRoleSet.FromMember(_currentMember, _hubStatus.IsAdmin);

    public string SearchQuery
    {
        get => _searchQuery;
        set { if (SetProperty(ref _searchQuery, value)) CurrentPage = 1; }
    }

    public string? SelectedProjectId
    {
        get => _selectedProjectId;
        set { if (SetProperty(ref _selectedProjectId, value)) CurrentPage = 1; }
    }

    public string? SelectedKind
    {
        get => _selectedKind;
        set { if (SetProperty(ref _selectedKind, value)) CurrentPage = 1; }
    }

    public string? SelectedState
    {
        get => _selectedState;
        set { if (SetProperty(ref _selectedState, value)) CurrentPage = 1; }
    }

    public BuildRouteFilter? SelectedRoute
    {
        get => _selectedRoute;
        set { if (SetProperty(ref _selectedRoute, value)) CurrentPage = 1; }
    }

    public string? SelectedInitiatorId
    {
        get => _selectedInitiatorId;
        set { if (SetProperty(ref _selectedInitiatorId, value)) CurrentPage = 1; }
    }

    public int PageSize
    {
        get => _pageSize;
        set { if (SetProperty(ref _pageSize, Math.Max(1, value))) CurrentPage = 1; }
    }

    public int CurrentPage
    {
        get => _currentPage;
        set => SetProperty(ref _currentPage, Math.Max(1, value));
    }

    public bool IsLoading
    {
        get => _isLoading;
        private set => SetProperty(ref _isLoading, value);
    }

    public string? ErrorMessage
    {
        get => _errorMessage;
        private set => SetProperty(ref _errorMessage, value);
    }

    public void ClearFilters()
    {
        SearchQuery = string.Empty;
        SelectedProjectId = null;
        SelectedKind = null;
        SelectedState = null;
        SelectedRoute = null;
        SelectedInitiatorId = null;
        CurrentPage = 1;
    }

    public void SeedData(
        IEnumerable<ProjectRecord>? projects = null,
        IEnumerable<RunRecord>? runs = null,
        IEnumerable<BuildJobRecord>? jobs = null)
    {
        if (projects is not null) _projects = projects.ToImmutableArray();
        if (runs is not null) _runs = runs.ToImmutableArray();
        if (jobs is not null) _jobs = jobs.ToImmutableArray();
        OnPropertyChanged(string.Empty);
    }

    public async Task LoadAsync(CancellationToken ct = default)
    {
        IsLoading = true;
        ErrorMessage = null;
        try
        {
            var (runs, _) = await _rpc.ListRunsAsync(new RunServiceListRunsRequest { PageSize = Math.Max(_pageSize, 50) }, ct).ConfigureAwait(false);
            var (jobs, _) = await _rpc.ListQueueAsync(includeRecent: true, ct: ct).ConfigureAwait(false);
            _runs = runs.ToImmutableArray();
            _jobs = jobs.ToImmutableArray();
            OnPropertyChanged(string.Empty);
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

    /// <summary>Cancels an active job when the caller initiated it (or holds Lead/Admin role).</summary>
    public async Task<bool> CancelOwnJobAsync(string jobId, CancellationToken ct = default)
    {
        var job = _jobs.FirstOrDefault(j => j.Id == jobId);
        if (job is null || !BuildJobPresentation.IsActiveState(job.State)) return false;

        var memberId = _currentMember?.Id ?? string.Empty;
        var allowed = RoleSet.IsLeadOrHigher || (!string.IsNullOrEmpty(memberId) && job.InitiatorId == memberId);
        if (!allowed)
        {
            ErrorMessage = "Only the job initiator, project lead, or admin can cancel this job.";
            return false;
        }

        ErrorMessage = null;
        try
        {
            var cancelled = await _rpc.CancelJobAsync(jobId, "cancelled_by_member", ct).ConfigureAwait(false);
            _jobs = ProtoConverters.Upsert(_jobs, cancelled, j => j.Id == cancelled.Id);
            OnPropertyChanged(string.Empty);
            return true;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return false;
        }
    }

    public IReadOnlyList<RunsHistoryRowModel> GetFilteredRows(GuildLocale locale, long? nowMs = null)
    {
        var now = nowMs ?? _clock.UtcNowMs();
        var window = _hubStatus.CurrentStatus?.Window;
        var memberId = _currentMember?.Id ?? string.Empty;
        var roleSet = RoleSet;
        var rows = new List<RunsHistoryRowModel>(_runs.Length + _jobs.Length);

        foreach (var run in _runs)
        {
            var projName = _projects.FirstOrDefault(p => p.Id == run.ProjectId)?.Name ?? (string.IsNullOrEmpty(run.ProjectId) ? "—" : run.ProjectId);
            var normKind = NormalizeRunKind(run.Kind);
            var normState = NormalizeState(string.IsNullOrEmpty(run.State) ? (run.Turn?.State ?? string.Empty) : run.State);
            var startMs = run.StartedAt ?? run.Turn?.StartedAt ?? 0L;
            var endMs = run.EndedAt ?? run.Turn?.EndedAt;
            var duration = BuildJobPresentation.FormatDuration(startMs > 0 ? startMs : null, endMs, now, locale);
            var title = !string.IsNullOrWhiteSpace(run.Summary) ? run.Summary : $"{normKind} · {run.Id}";
            var routeLabel = WorkspaceL10n.Format(locale, "job.route.hub");
            var haystack = $"{run.Id} {run.RefId} {title} {run.ProjectId} {projName} {run.InitiatorId} {normKind} {normState} {routeLabel}".ToLowerInvariant();

            rows.Add(new RunsHistoryRowModel(
                Id: $"run:{run.Id}",
                Source: RunsHistorySourceKind.Run,
                RunId: run.Id,
                JobId: null,
                ThreadId: string.IsNullOrEmpty(run.ThreadId) ? null : run.ThreadId,
                ProjectId: run.ProjectId,
                ProjectName: projName,
                Title: title,
                Summary: run.Turn is not null ? $"{run.Turn.Backend} · {run.Turn.Model}" : run.Id,
                NormalizedKind: normKind,
                KindLabel: normKind,
                NormalizedState: normState,
                StateLabel: normState,
                StateTone: ToneForNormalizedState(normState),
                StateIconKey: "GhIconRunsPath",
                RouteCategory: BuildRouteFilter.Hub,
                RouteLabel: routeLabel,
                RouteIconKey: "GhIconHubStatusPath",
                RouteTone: StatusChipTone.Neutral,
                InitiatorId: run.InitiatorId,
                StartedAt: startMs,
                DurationText: duration,
                CostText: run.CostMicro > 0 ? BuildJobPresentation.FormatCostMicro(run.CostMicro) : null,
                Signing: null,
                CanCancelOwnJob: false,
                SearchHaystack: haystack));
        }

        foreach (var job in _jobs)
        {
            var projName = _projects.FirstOrDefault(p => p.Id == job.ProjectId)?.Name ?? (string.IsNullOrEmpty(job.ProjectId) ? "—" : job.ProjectId);
            var normKind = NormalizeJobKind(job.Kind);
            var normState = NormalizeState(job.State);
            var st = BuildJobPresentation.GetStateMetadata(job.State, locale);
            var routeCat = BuildJobPresentation.GetRouteCategory(job);
            var routeDisp = BuildJobPresentation.GetRanOnDisplay(job, window, locale, _timeZone);
            var signing = BuildJobPresentation.GetSigningModel(job, locale);
            var startMs = job.StartedAt ?? job.EnqueuedAt;
            var duration = BuildJobPresentation.FormatDuration(job.StartedAt, job.EndedAt, now, locale);
            var title = !string.IsNullOrWhiteSpace(job.Title) ? job.Title : $"{BuildJobPresentation.GetKindLabel(job.Kind)} · {projName}";
            var canCancel = BuildJobPresentation.IsActiveState(job.State)
                && (roleSet.IsLeadOrHigher || (!string.IsNullOrEmpty(memberId) && job.InitiatorId == memberId));
            var haystack = $"{job.Id} {title} {job.Summary} {job.ProjectId} {projName} {job.InitiatorId} {normKind} {normState} {routeDisp.Label} {job.SrcCommit} {signing.WindowsProviderLabel}".ToLowerInvariant();

            rows.Add(new RunsHistoryRowModel(
                Id: $"job:{job.Id}",
                Source: RunsHistorySourceKind.BuildJob,
                RunId: string.IsNullOrEmpty(job.TurnId) ? null : job.TurnId,
                JobId: job.Id,
                ThreadId: string.IsNullOrEmpty(job.ThreadId) ? null : job.ThreadId,
                ProjectId: job.ProjectId,
                ProjectName: projName,
                Title: title,
                Summary: string.IsNullOrEmpty(job.Summary) ? job.Id : job.Summary,
                NormalizedKind: normKind,
                KindLabel: BuildJobPresentation.GetKindLabel(job.Kind),
                NormalizedState: normState,
                StateLabel: st.Label,
                StateTone: st.Tone,
                StateIconKey: st.IconKey,
                RouteCategory: routeCat,
                RouteLabel: routeDisp.Label,
                RouteIconKey: routeDisp.IconKey,
                RouteTone: routeDisp.Tone,
                InitiatorId: job.InitiatorId,
                StartedAt: startMs,
                DurationText: duration,
                CostText: null,
                Signing: signing.HasContent ? signing : null,
                CanCancelOwnJob: canCancel,
                SearchHaystack: haystack));
        }

        var tokens = (_searchQuery ?? string.Empty).Trim().ToLowerInvariant().Split(' ', StringSplitOptions.RemoveEmptyEntries);
        return rows
            .Where(r => string.IsNullOrEmpty(_selectedProjectId) || r.ProjectId == _selectedProjectId)
            .Where(r => string.IsNullOrEmpty(_selectedKind) || r.NormalizedKind == _selectedKind)
            .Where(r => string.IsNullOrEmpty(_selectedState) || r.NormalizedState == _selectedState)
            .Where(r => !_selectedRoute.HasValue || r.RouteCategory == _selectedRoute.Value)
            .Where(r => string.IsNullOrEmpty(_selectedInitiatorId) || r.InitiatorId == _selectedInitiatorId)
            .Where(r => tokens.Length == 0 || tokens.All(t => r.SearchHaystack.Contains(t, StringComparison.Ordinal)))
            .OrderByDescending(static r => r.StartedAt)
            .ThenBy(static r => r.Id, StringComparer.Ordinal)
            .ToArray();
    }

    public (IReadOnlyList<RunsHistoryRowModel> Rows, int TotalCount, int Page, int TotalPages) GetPaginatedRows(GuildLocale locale, long? nowMs = null)
    {
        var filtered = GetFilteredRows(locale, nowMs);
        var totalPages = Math.Max(1, (int)Math.Ceiling(filtered.Count / (double)_pageSize));
        var page = Math.Clamp(_currentPage, 1, totalPages);
        var slice = filtered.Skip((page - 1) * _pageSize).Take(_pageSize).ToArray();
        return (slice, filtered.Count, page, totalPages);
    }

    private static string NormalizeRunKind(string kind)
        => (kind ?? string.Empty).Replace("RUN_KIND_", string.Empty, StringComparison.Ordinal).ToLowerInvariant() switch
        {
            "" or "unspecified" => "turn",
            var s => s,
        };

    private static string NormalizeJobKind(string kind)
        => (kind ?? string.Empty).Replace("JOB_KIND_", string.Empty, StringComparison.Ordinal).ToLowerInvariant() switch
        {
            "" or "unspecified" => "compile",
            var s => s,
        };

    private static string NormalizeState(string state)
        => (state ?? string.Empty)
            .Replace("JOB_STATE_", string.Empty, StringComparison.Ordinal)
            .Replace("TURN_STATE_", string.Empty, StringComparison.Ordinal)
            .ToLowerInvariant() switch
        {
            "completed" => "succeeded",
            "stopped" => "cancelled",
            var s => s,
        };

    private static StatusChipTone ToneForNormalizedState(string state) => state switch
    {
        "succeeded" => StatusChipTone.Success,
        "failed" or "timed_out" => StatusChipTone.Critical,
        "running" or "starting" or "steering" => StatusChipTone.Brand,
        "interrupted" or "held" => StatusChipTone.Warning,
        "queued" or "waiting" or "pending" => StatusChipTone.Info,
        _ => StatusChipTone.Neutral,
    };
}
