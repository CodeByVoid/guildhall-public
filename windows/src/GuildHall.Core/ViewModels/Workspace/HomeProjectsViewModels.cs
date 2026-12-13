// WP-152 pure cross-platform ViewModels for P02 Home, P03 Projects, P04 Project overview,
// and P06 New thread (shared/private visibility with D2 private explanation & nullable R50 budget).
// Spec: Dev Plan §4.7, §8.4, §22 WP-152 (parity with WP-141); Master Plan 19.3, D2, R13, R14, R37, R42, R48, R50.

using System.Collections.Immutable;
using System.Globalization;
using CommunityToolkit.Mvvm.ComponentModel;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.L10n;
using GuildHall.Core.State.Reducers;
using GuildHall.Core.Stores;

namespace GuildHall.Core.ViewModels.Workspace;

// ============================================================================
// P02 Home
// ============================================================================

public enum HomeThreadFilter
{
    All,
    Shared,
    MyPrivate,
}

public sealed record HomeJobRowModel(
    string Id,
    BuildJobRecord Job,
    string Title,
    string ProjectName,
    string KindLabel,
    string StateLabel,
    StatusChipTone StateTone,
    string StateIconKey,
    int? Position,
    string? PositionBadge,
    string RouteLabel,
    string RouteIconKey,
    StatusChipTone RouteTone,
    string? EtaText,
    string? WindowWaitText,
    string? ManualWindowAttribution,
    bool IsActive,
    bool CanCancel);

/// <summary>ViewModel for P02 Home: live "My jobs" strip, dynamic window banner, active threads, unread badge.</summary>
public sealed class HomeViewModel : ObservableObject
{
    private readonly IWorkspaceRpcClient _rpc;
    private readonly HubStatusStore _hubStatus;
    private readonly IGuildClock _clock;
    private readonly TimeZoneInfo _timeZone;

    private MeState _meState = MeState.Initial();
    private BuildqState _buildqState = BuildqState.Initial();
    private ImmutableArray<ProjectRecord> _projects = ImmutableArray<ProjectRecord>.Empty;
    private ImmutableArray<ThreadRecord> _fetchedThreads = ImmutableArray<ThreadRecord>.Empty;
    private MemberRecord? _currentMember;
    private HomeThreadFilter _threadFilter = HomeThreadFilter.All;
    private bool _isLoading;
    private string? _errorMessage;

    public HomeViewModel(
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
        set
        {
            if (SetProperty(ref _currentMember, value))
            {
                OnPropertyChanged(nameof(RoleSet));
            }
        }
    }

    public WorkspaceRoleSet RoleSet => WorkspaceRoleSet.FromMember(_currentMember, _hubStatus.IsAdmin);
    public MeState MeState => _meState;
    public BuildqState BuildqState => _buildqState;
    public ImmutableArray<ProjectRecord> Projects => _projects;

    public HomeThreadFilter ThreadFilter
    {
        get => _threadFilter;
        set => SetProperty(ref _threadFilter, value);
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

    public int UnreadNotificationCount
    {
        get
        {
            if (_meState.Unread > 0) return _meState.Unread;
            var unreadState = ProtoEnumName.Get(NotificationState.Unread);
            return _meState.Notifications.Count(n => n.State == unreadState);
        }
    }

    public IReadOnlyList<NotificationRecord> RecentNotifications
        => _meState.Notifications.OrderByDescending(static n => n.At).Take(6).ToArray();

    public IReadOnlyList<SignOffRequestRecord> PendingSignoffs
    {
        get
        {
            var pending = ProtoEnumName.Get(SignOffState.Pending);
            return _meState.SignoffCards.Where(s => string.IsNullOrEmpty(s.State) || s.State == pending).ToArray();
        }
    }

    public string GetGreeting(GuildLocale locale)
    {
        var name = !string.IsNullOrWhiteSpace(_currentMember?.Name)
            ? _currentMember.Name
            : WorkspaceL10n.Format(locale, "role.member");
        return WorkspaceL10n.Format(locale, "home.greeting", ("name", name));
    }

    public string GetProjectName(string projectId)
    {
        if (string.IsNullOrEmpty(projectId)) return string.Empty;
        return _projects.FirstOrDefault(p => p.Id == projectId)?.Name ?? projectId;
    }

    /// <summary>Applies incoming live stream frames (<c>me</c>, <c>buildq</c>, <c>hub</c>) for sub-second updates.</summary>
    public void ApplyServerFrame(ServerFrame frame)
    {
        ArgumentNullException.ThrowIfNull(frame);

        var nextMe = MeReducer.Reduce(_meState, frame);
        if (!ReferenceEquals(nextMe, _meState) && nextMe.LastOutcome is ReducerOutcome.Snapshot or ReducerOutcome.Applied)
        {
            _meState = nextMe;
            if (nextMe.Member is not null) _currentMember = nextMe.Member;
            OnPropertyChanged(nameof(MeState));
            OnPropertyChanged(nameof(UnreadNotificationCount));
            OnPropertyChanged(nameof(RecentNotifications));
            OnPropertyChanged(nameof(PendingSignoffs));
        }

        var nextBuildq = BuildQueueReducer.Reduce(_buildqState, frame);
        if (!ReferenceEquals(nextBuildq, _buildqState) && nextBuildq.LastOutcome is ReducerOutcome.Snapshot or ReducerOutcome.Applied)
        {
            _buildqState = nextBuildq;
            OnPropertyChanged(nameof(BuildqState));
        }

        if (frame.FrameCase is ServerFrame.FrameOneofCase.HubStatus or ServerFrame.FrameOneofCase.Welcome)
        {
            _hubStatus.ApplyServerFrame(frame);
        }
    }

    public void SeedState(
        MeState? me = null,
        BuildqState? buildq = null,
        IEnumerable<ProjectRecord>? projects = null,
        IEnumerable<ThreadRecord>? threads = null)
    {
        if (me is not null) _meState = me;
        if (buildq is not null) _buildqState = buildq;
        if (projects is not null) _projects = projects.ToImmutableArray();
        if (threads is not null) _fetchedThreads = threads.ToImmutableArray();
        OnPropertyChanged(string.Empty);
    }

    public async Task RefreshAsync(CancellationToken ct = default)
    {
        IsLoading = true;
        ErrorMessage = null;
        try
        {
            var projects = await _rpc.ListProjectsAsync(ct: ct).ConfigureAwait(false);
            _projects = projects.ToImmutableArray();

            var threads = await _rpc.ListThreadsAsync(ct: ct).ConfigureAwait(false);
            _fetchedThreads = threads.ToImmutableArray();

            var (jobs, status) = await _rpc.ListQueueAsync(includeRecent: true, mineOnly: false, ct: ct).ConfigureAwait(false);
            _buildqState = _buildqState with
            {
                Jobs = jobs.ToImmutableArray(),
                Status = status ?? _buildqState.Status,
            };

            var (notifications, unread, _) = await _rpc.ListNotificationsAsync(ct).ConfigureAwait(false);
            if (notifications.Count > 0 || _meState.Notifications.IsEmpty)
            {
                _meState = _meState with
                {
                    Notifications = notifications.ToImmutableArray(),
                    Unread = unread,
                };
            }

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

    public async Task CancelMyJobAsync(string jobId, CancellationToken ct = default)
    {
        ErrorMessage = null;
        try
        {
            var cancelled = await _rpc.CancelJobAsync(jobId, ct: ct).ConfigureAwait(false);
            _buildqState = _buildqState with
            {
                Jobs = ProtoConverters.Upsert(_buildqState.Jobs, cancelled, j => j.Id == cancelled.Id),
            };
            _meState = _meState with
            {
                MyJobs = ProtoConverters.Upsert(_meState.MyJobs, cancelled, j => j.Id == cancelled.Id),
            };
            OnPropertyChanged(nameof(BuildqState));
            OnPropertyChanged(nameof(MeState));
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
        }
    }

    /// <summary>Visible active threads enforcing strict D2 private-thread creator isolation.</summary>
    public IReadOnlyList<ThreadRecord> GetFilteredActiveThreads()
    {
        var memberId = _currentMember?.Id ?? string.Empty;
        var privateVis = ProtoEnumName.Get(ThreadVisibility.Private);
        var sharedVis = ProtoEnumName.Get(ThreadVisibility.Shared);
        var archived = ProtoEnumName.Get(ThreadStatus.Archived);
        var done = ProtoEnumName.Get(ThreadStatus.Done);

        var byId = new Dictionary<string, ThreadRecord>(StringComparer.Ordinal);
        foreach (var t in _fetchedThreads) byId[t.Id] = t;
        foreach (var t in _meState.MyThreads) byId[t.Id] = t;

        return byId.Values
            .Where(t =>
            {
                if (t.Status == archived || t.Status == done) return false;
                if (t.Visibility == privateVis && !string.IsNullOrEmpty(memberId) && !string.IsNullOrEmpty(t.CreatorId) && t.CreatorId != memberId)
                {
                    return false;
                }

                return _threadFilter switch
                {
                    HomeThreadFilter.Shared => t.Visibility == sharedVis || string.IsNullOrEmpty(t.Visibility),
                    HomeThreadFilter.MyPrivate => t.Visibility == privateVis,
                    _ => true,
                };
            })
            .OrderByDescending(static t => t.UpdatedAt)
            .ThenBy(static t => t.Id, StringComparer.Ordinal)
            .ToArray();
    }

    /// <summary>Member's live jobs merged from <c>buildq</c> and <c>me.my_jobs</c> (fresher <c>buildq</c> wins).</summary>
    public IReadOnlyList<BuildJobRecord> GetMyRawJobs()
    {
        var memberId = _currentMember?.Id ?? string.Empty;
        var byId = new Dictionary<string, BuildJobRecord>(StringComparer.Ordinal);
        foreach (var j in _meState.MyJobs) byId[j.Id] = j;
        foreach (var j in _buildqState.Jobs)
        {
            if (string.IsNullOrEmpty(memberId) || string.IsNullOrEmpty(j.InitiatorId) || j.InitiatorId == memberId || byId.ContainsKey(j.Id))
            {
                byId[j.Id] = j;
            }
        }

        return byId.Values
            .OrderBy(j => SortRank(j.State))
            .ThenBy(j => BuildJobPresentation.IsQueuedOrHeldState(j.State) && j.Position > 0 ? j.Position : int.MaxValue)
            .ThenByDescending(j => j.EndedAt ?? j.StartedAt ?? j.EnqueuedAt)
            .ThenBy(static j => j.Id, StringComparer.Ordinal)
            .ToArray();
    }

    public IReadOnlyList<HomeJobRowModel> GetMyJobRows(GuildLocale locale, long? nowMs = null)
    {
        var now = nowMs ?? _clock.UtcNowMs();
        var window = _hubStatus.CurrentStatus?.Window;
        var queueManual = _buildqState.Status?.ManualWindow;
        var memberId = _currentMember?.Id ?? string.Empty;
        var roleSet = RoleSet;

        return GetMyRawJobs().Select(job =>
        {
            var st = BuildJobPresentation.GetStateMetadata(job.State, locale);
            var rt = BuildJobPresentation.GetQueueRouteDisplay(job, window, locale, _timeZone);
            var isQueued = BuildJobPresentation.IsQueuedOrHeldState(job.State);
            int? pos = isQueued && job.Position > 0 ? job.Position : null;
            var posBadge = pos.HasValue
                ? WorkspaceL10n.Format(locale, "win.home.myJobs.positionBadge", ("n", pos.Value))
                : null;
            var projName = GetProjectName(job.ProjectId);
            var kind = BuildJobPresentation.GetKindLabel(job.Kind);
            var title = !string.IsNullOrWhiteSpace(job.Title) ? job.Title : $"{kind} · {projName}";
            var eta = BuildJobPresentation.FormatEtaDisplayText(job, locale, now, _timeZone);
            var manualAttr = (BuildJobPresentation.IsHeavyJob(job) || job.ManualWindow is not null || window is { Manual: true })
                ? BuildJobPresentation.FormatManualWindowAttribution(job.ManualWindow, queueManual, window, locale, _timeZone)
                : null;
            var active = BuildJobPresentation.IsActiveState(job.State);
            var canCancel = active && (roleSet.IsLeadOrHigher || string.IsNullOrEmpty(memberId) || job.InitiatorId == memberId);

            return new HomeJobRowModel(
                Id: job.Id,
                Job: job,
                Title: title,
                ProjectName: projName,
                KindLabel: kind,
                StateLabel: st.Label,
                StateTone: st.Tone,
                StateIconKey: st.IconKey,
                Position: pos,
                PositionBadge: posBadge,
                RouteLabel: rt.Label,
                RouteIconKey: rt.IconKey,
                RouteTone: rt.Tone,
                EtaText: eta,
                WindowWaitText: rt.WindowWaitText,
                ManualWindowAttribution: manualAttr,
                IsActive: active,
                CanCancel: canCancel);
        }).ToArray();
    }

    /// <summary>
    /// Computes the dynamic V6 exclusive-window banner for P02 Home (R13, R14, R37, R48).
    /// Always renders from configured <c>{start}</c>, <c>{end}</c>, <c>{countdown}</c>; never hardcodes clock literals.
    /// </summary>
    public WorkspaceWindowBannerModel? GetWindowBanner(GuildLocale locale, long? nowMs = null)
    {
        var status = _hubStatus.CurrentStatus;
        var window = status?.Window;
        var queueManual = _buildqState.Status?.ManualWindow;
        var myJobs = GetMyRawJobs();
        var jobManual = myJobs.Select(static j => j.ManualWindow).FirstOrDefault(static m => m is not null);
        var now = nowMs ?? _clock.UtcNowMs();

        var isManualActive = window is { Manual: true } || queueManual is not null || jobManual is not null;
        var windowStateOpen = window?.State == ProtoEnumName.Get(WindowState.Active)
            || window?.State == ProtoEnumName.Get(WindowState.Draining);
        var isWindowActive = window is { Active: true } || windowStateOpen || isManualActive;

        var windowKind = ProtoEnumName.Get(DegradedKind.WindowActive);
        var affectsViaHub = status?.AffectsMe.Contains(windowKind, StringComparer.Ordinal) == true;
        var hasWindowWaitingJob = myJobs.Any(j => BuildJobPresentation.IsActiveState(j.State) && BuildJobPresentation.IsWindowWaiting(j));
        var hasHeavyQueuedJob = myJobs.Any(j => BuildJobPresentation.IsQueuedOrHeldState(j.State) && BuildJobPresentation.IsHeavyJob(j));
        var hasWaitingTurn = GetFilteredActiveThreads().Any(t => string.Equals(t.WaitingReason, "exclusive_window", StringComparison.Ordinal));

        bool shouldDisplay;
        if (isManualActive)
        {
            shouldDisplay = true;
        }
        else if (isWindowActive)
        {
            shouldDisplay = affectsViaHub || hasWindowWaitingJob || hasHeavyQueuedJob || hasWaitingTurn || myJobs.Any(j => BuildJobPresentation.IsActiveState(j.State));
        }
        else if (window is { Enabled: true, Effective: true })
        {
            if (hasWindowWaitingJob)
            {
                shouldDisplay = true;
            }
            else if (affectsViaHub || hasHeavyQueuedJob || hasWaitingTurn)
            {
                if (window.NextStartAt is long nextStart)
                {
                    var remaining = nextStart - now;
                    shouldDisplay = remaining >= 0 && remaining <= HubStatusStore.PreWindowBannerLeadMs;
                }
                else
                {
                    shouldDisplay = true;
                }
            }
            else
            {
                shouldDisplay = false;
            }
        }
        else
        {
            shouldDisplay = false;
        }

        if (!shouldDisplay)
        {
            return null;
        }

        var startStr = BuildJobPresentation.ResolveWindowStart(window, locale, _timeZone) ?? string.Empty;
        var endStr = BuildJobPresentation.ResolveWindowEnd(window, locale, _timeZone) ?? string.Empty;
        var targetMs = isWindowActive ? window?.NextEndAt : window?.NextStartAt;
        var countdownStr = targetMs.HasValue
            ? GuildL10n.Shared.FormatCountdown(Math.Max(0L, (targetMs.Value - now) / 1000L), locale)
            : string.Empty;

        var startedByAttr = BuildJobPresentation.FormatManualWindowAttribution(jobManual, queueManual, window, locale, _timeZone);

        string headline;
        if (isManualActive && (jobManual ?? queueManual) is { } manualSource)
        {
            var actor = !string.IsNullOrEmpty(manualSource.ByName) ? manualSource.ByName : manualSource.By;
            var startedAt = manualSource.At > 0
                ? GuildL10n.FormatClockTime(manualSource.At, locale, clock24H: true, _timeZone)
                : "—";
            headline = !string.IsNullOrEmpty(endStr)
                ? WorkspaceL10n.Format(locale, "window.banner.manual", ("name", actor), ("time", startedAt), ("end", endStr))
                : WorkspaceL10n.Format(locale, "heavyjobs.startedBy", ("name", actor), ("time", startedAt));
        }
        else if (isManualActive && window is not null && !string.IsNullOrEmpty(window.ManualBy))
        {
            var startedAt = window.ManualAt is > 0
                ? GuildL10n.FormatClockTime(window.ManualAt.Value, locale, clock24H: true, _timeZone)
                : "—";
            headline = !string.IsNullOrEmpty(endStr)
                ? WorkspaceL10n.Format(locale, "window.banner.manual", ("name", window.ManualBy), ("time", startedAt), ("end", endStr))
                : WorkspaceL10n.Format(locale, "heavyjobs.startedBy", ("name", window.ManualBy), ("time", startedAt));
        }
        else if (isWindowActive)
        {
            if (!string.IsNullOrEmpty(countdownStr) && !string.IsNullOrEmpty(endStr))
                headline = WorkspaceL10n.Format(locale, "window.banner.active.turn", ("end", endStr), ("countdown", countdownStr));
            else if (!string.IsNullOrEmpty(endStr))
                headline = WorkspaceL10n.Format(locale, "window.banner.during", ("end", endStr));
            else
                headline = WorkspaceL10n.Format(locale, "hub.status.window.title");
        }
        else
        {
            if (!string.IsNullOrEmpty(countdownStr) && !string.IsNullOrEmpty(startStr))
                headline = WorkspaceL10n.Format(locale, "window.banner.before", ("start", startStr), ("countdown", countdownStr));
            else if (!string.IsNullOrEmpty(startStr))
                headline = WorkspaceL10n.Format(locale, "job.wait.heavyWindow", ("start", startStr));
            else
                headline = WorkspaceL10n.Format(locale, "job.wait.heavyManual");
        }

        var rangeText = !string.IsNullOrEmpty(startStr) && !string.IsNullOrEmpty(endStr)
            ? WorkspaceL10n.Format(locale, "win.home.window.scheduleRange", ("start", startStr), ("end", endStr))
            : null;
        var countdownBadge = !string.IsNullOrEmpty(countdownStr)
            ? WorkspaceL10n.Format(locale, "win.home.window.countdownBadge", ("countdown", countdownStr))
            : null;

        return new WorkspaceWindowBannerModel(
            IsActive: isWindowActive,
            IsManual: isManualActive,
            StartTime: startStr,
            EndTime: endStr,
            CountdownText: countdownStr,
            HeadlineText: headline,
            ScheduleRangeText: rangeText,
            CountdownBadgeText: countdownBadge,
            StartedByAttribution: startedByAttr,
            Tone: isWindowActive ? StatusChipTone.Warning : StatusChipTone.Info);
    }

    private static int SortRank(string? state)
    {
        if (state == ProtoEnumName.Get(JobState.Running)) return 0;
        if (state == ProtoEnumName.Get(JobState.Preparing)) return 1;
        if (state == ProtoEnumName.Get(JobState.Queued)) return 2;
        if (state == ProtoEnumName.Get(JobState.Held)) return 3;
        if (state == ProtoEnumName.Get(JobState.Interrupted)) return 4;
        if (state == ProtoEnumName.Get(JobState.Failed)) return 5;
        return 6;
    }
}

// ============================================================================
// P03 Projects
// ============================================================================

/// <summary>ViewModel for P03 Projects list, filtering, and creation.</summary>
public sealed class ProjectsViewModel : ObservableObject
{
    private readonly IWorkspaceRpcClient _rpc;
    private ImmutableArray<ProjectRecord> _projects = ImmutableArray<ProjectRecord>.Empty;
    private string _searchQuery = string.Empty;
    private bool _includeArchived;
    private string _newProjectName = string.Empty;
    private string _newProjectBackend = "hermes";
    private string _newProjectRepoUrl = string.Empty;
    private bool _isLoading;
    private bool _isCreating;
    private string? _errorMessage;
    private string? _validationError;

    public ProjectsViewModel(IWorkspaceRpcClient rpc)
    {
        _rpc = rpc ?? throw new ArgumentNullException(nameof(rpc));
    }

    public ImmutableArray<ProjectRecord> Projects => _projects;

    public string SearchQuery
    {
        get => _searchQuery;
        set
        {
            if (SetProperty(ref _searchQuery, value))
            {
                OnPropertyChanged(nameof(FilteredProjects));
            }
        }
    }

    public bool IncludeArchived
    {
        get => _includeArchived;
        set
        {
            if (SetProperty(ref _includeArchived, value))
            {
                OnPropertyChanged(nameof(FilteredProjects));
            }
        }
    }

    public string NewProjectName
    {
        get => _newProjectName;
        set => SetProperty(ref _newProjectName, value);
    }

    public string NewProjectBackend
    {
        get => _newProjectBackend;
        set => SetProperty(ref _newProjectBackend, value);
    }

    public string NewProjectRepoUrl
    {
        get => _newProjectRepoUrl;
        set => SetProperty(ref _newProjectRepoUrl, value);
    }

    public bool IsLoading
    {
        get => _isLoading;
        private set => SetProperty(ref _isLoading, value);
    }

    public bool IsCreating
    {
        get => _isCreating;
        private set => SetProperty(ref _isCreating, value);
    }

    public string? ErrorMessage
    {
        get => _errorMessage;
        private set => SetProperty(ref _errorMessage, value);
    }

    public string? ValidationError
    {
        get => _validationError;
        private set => SetProperty(ref _validationError, value);
    }

    public IReadOnlyList<ProjectRecord> FilteredProjects
    {
        get
        {
            var q = _searchQuery.Trim();
            return _projects
                .Where(p => _includeArchived || !string.Equals(p.Stage, "archived", StringComparison.OrdinalIgnoreCase))
                .Where(p => string.IsNullOrEmpty(q)
                    || p.Name.Contains(q, StringComparison.OrdinalIgnoreCase)
                    || p.Stage.Contains(q, StringComparison.OrdinalIgnoreCase)
                    || p.Id.Contains(q, StringComparison.OrdinalIgnoreCase))
                .OrderBy(static p => p.Name, StringComparer.OrdinalIgnoreCase)
                .ToArray();
        }
    }

    public void SeedProjects(IEnumerable<ProjectRecord> projects)
    {
        _projects = projects.ToImmutableArray();
        OnPropertyChanged(nameof(Projects));
        OnPropertyChanged(nameof(FilteredProjects));
    }

    public async Task LoadAsync(CancellationToken ct = default)
    {
        IsLoading = true;
        ErrorMessage = null;
        try
        {
            var loaded = await _rpc.ListProjectsAsync(_searchQuery, _includeArchived, ct).ConfigureAwait(false);
            _projects = loaded.ToImmutableArray();
            OnPropertyChanged(nameof(Projects));
            OnPropertyChanged(nameof(FilteredProjects));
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

    public async Task<ProjectRecord?> CreateProjectAsync(GuildLocale locale, string organizationId = "org_1", CancellationToken ct = default)
    {
        ValidationError = null;
        ErrorMessage = null;
        var trimmed = _newProjectName.Trim();
        if (string.IsNullOrEmpty(trimmed))
        {
            ValidationError = WorkspaceL10n.Format(locale, "win.projects.create.nameRequired");
            return null;
        }

        IsCreating = true;
        try
        {
            var created = await _rpc.CreateProjectAsync(new CreateProjectRequest
            {
                IdempotencyKey = GuildUuidV7.Generate(),
                OrganizationId = organizationId,
                Name = trimmed,
                DefaultBackend = string.IsNullOrWhiteSpace(_newProjectBackend) ? "hermes" : _newProjectBackend.Trim(),
                RepositoryUrl = _newProjectRepoUrl.Trim(),
            }, ct).ConfigureAwait(false);

            _projects = ProtoConverters.Upsert(_projects, created, p => p.Id == created.Id);
            NewProjectName = string.Empty;
            NewProjectRepoUrl = string.Empty;
            OnPropertyChanged(nameof(Projects));
            OnPropertyChanged(nameof(FilteredProjects));
            return created;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return null;
        }
        finally
        {
            IsCreating = false;
        }
    }
}

// ============================================================================
// P04 Project Overview
// ============================================================================

/// <summary>ViewModel for P04 Project overview: KPIs, nullable Unlimited budget (R50), threads, builds, members.</summary>
public sealed class ProjectOverviewViewModel : ObservableObject
{
    private readonly IWorkspaceRpcClient _rpc;
    private readonly HubStatusStore _hubStatus;
    private readonly IGuildClock _clock;
    private readonly TimeZoneInfo _timeZone;

    private ProjectOverviewRecord? _overview;
    private ImmutableArray<ThreadRecord> _threads = ImmutableArray<ThreadRecord>.Empty;
    private ImmutableArray<BuildJobRecord> _jobs = ImmutableArray<BuildJobRecord>.Empty;
    private bool _isLoading;
    private string? _errorMessage;

    public ProjectOverviewViewModel(
        string projectId,
        IWorkspaceRpcClient rpc,
        HubStatusStore hubStatus,
        IGuildClock? clock = null,
        TimeZoneInfo? timeZone = null)
    {
        ProjectId = projectId ?? string.Empty;
        _rpc = rpc ?? throw new ArgumentNullException(nameof(rpc));
        _hubStatus = hubStatus ?? throw new ArgumentNullException(nameof(hubStatus));
        _clock = clock ?? hubStatus.Clock;
        _timeZone = timeZone ?? TimeZoneInfo.Local;
    }

    public string ProjectId { get; }
    public ProjectOverviewRecord? Overview => _overview;
    public ImmutableArray<ThreadRecord> Threads => _threads;
    public ImmutableArray<BuildJobRecord> Jobs => _jobs;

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

    /// <summary>R50: nullable budget displays "Unlimited" / "不限" when unset, with zero warning banner.</summary>
    public bool HasBudgetCap => _overview?.CapMicro is > 0;

    public string FormatBudgetSummary(GuildLocale locale)
    {
        var spend = BuildJobPresentation.FormatCostMicro(_overview?.SpendMicro ?? 0);
        var cap = _overview?.CapMicro is > 0
            ? BuildJobPresentation.FormatCostMicro(_overview.CapMicro.Value)
            : WorkspaceL10n.Format(locale, "budget.unlimited");
        return WorkspaceL10n.Format(locale, "win.projectOverview.spendFormat", ("spend", spend), ("cap", cap));
    }

    public IReadOnlyList<HomeJobRowModel> GetProjectJobRows(GuildLocale locale, long? nowMs = null)
    {
        var now = nowMs ?? _clock.UtcNowMs();
        var window = _hubStatus.CurrentStatus?.Window;
        var projectName = _overview?.Project.Name ?? ProjectId;

        return _jobs.Select(job =>
        {
            var st = BuildJobPresentation.GetStateMetadata(job.State, locale);
            var rt = BuildJobPresentation.GetQueueRouteDisplay(job, window, locale, _timeZone);
            var isQueued = BuildJobPresentation.IsQueuedOrHeldState(job.State);
            int? pos = isQueued && job.Position > 0 ? job.Position : null;
            return new HomeJobRowModel(
                Id: job.Id,
                Job: job,
                Title: !string.IsNullOrEmpty(job.Title) ? job.Title : $"{BuildJobPresentation.GetKindLabel(job.Kind)} · {projectName}",
                ProjectName: projectName,
                KindLabel: BuildJobPresentation.GetKindLabel(job.Kind),
                StateLabel: st.Label,
                StateTone: st.Tone,
                StateIconKey: st.IconKey,
                Position: pos,
                PositionBadge: pos.HasValue ? WorkspaceL10n.Format(locale, "win.home.myJobs.positionBadge", ("n", pos.Value)) : null,
                RouteLabel: rt.Label,
                RouteIconKey: rt.IconKey,
                RouteTone: rt.Tone,
                EtaText: BuildJobPresentation.FormatEtaDisplayText(job, locale, now, _timeZone),
                WindowWaitText: rt.WindowWaitText,
                ManualWindowAttribution: BuildJobPresentation.FormatManualWindowAttribution(job.ManualWindow, null, window, locale, _timeZone),
                IsActive: BuildJobPresentation.IsActiveState(job.State),
                CanCancel: BuildJobPresentation.IsActiveState(job.State));
        }).ToArray();
    }

    public async Task LoadAsync(CancellationToken ct = default)
    {
        if (string.IsNullOrWhiteSpace(ProjectId)) return;
        IsLoading = true;
        ErrorMessage = null;
        try
        {
            var overview = await _rpc.GetProjectOverviewAsync(ProjectId, ct).ConfigureAwait(false);
            var threads = await _rpc.ListThreadsAsync(projectId: ProjectId, ct: ct).ConfigureAwait(false);
            var (jobs, _) = await _rpc.ListQueueAsync(projectId: ProjectId, includeRecent: true, ct: ct).ConfigureAwait(false);

            _overview = overview;
            _threads = threads.OrderByDescending(static t => t.UpdatedAt).ToImmutableArray();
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
}

// ============================================================================
// P06 New Thread
// ============================================================================

public enum NewThreadVisibilityChoice
{
    Shared,
    Private,
}

public enum AgentProfileOption
{
    ProjectDefault,
    Hermes,
    ClaudeCode,
    Codex,
    AcpAntigravity,
}

public enum ThreadBudgetParseKind
{
    Unlimited,
    CapMicro,
    Invalid,
}

/// <summary>ViewModel for P06 New thread: Shared vs Private (with D2 notice), agent picker, nullable R50 budget.</summary>
public sealed class NewThreadViewModel : ObservableObject
{
    private readonly IWorkspaceRpcClient _rpc;
    private ImmutableArray<ProjectRecord> _availableProjects = ImmutableArray<ProjectRecord>.Empty;
    private string? _selectedProjectId;
    private string _title = string.Empty;
    private string _initialPrompt = string.Empty;
    private AgentProfileOption _agentProfile = AgentProfileOption.ProjectDefault;
    private NewThreadVisibilityChoice _visibility = NewThreadVisibilityChoice.Shared;
    private string _budgetDollarsText = string.Empty;
    private string _idempotencyKey = GuildUuidV7.Generate();
    private bool _isSubmitting;
    private string? _validationError;
    private string? _submitError;
    private ThreadRecord? _createdThread;

    public NewThreadViewModel(
        IWorkspaceRpcClient rpc,
        IEnumerable<ProjectRecord>? availableProjects = null,
        string? preselectedProjectId = null)
    {
        _rpc = rpc ?? throw new ArgumentNullException(nameof(rpc));
        if (availableProjects is not null)
        {
            _availableProjects = availableProjects.ToImmutableArray();
        }

        _selectedProjectId = !string.IsNullOrWhiteSpace(preselectedProjectId)
            ? preselectedProjectId
            : _availableProjects.FirstOrDefault()?.Id;
    }

    public ImmutableArray<ProjectRecord> AvailableProjects => _availableProjects;

    public string? SelectedProjectId
    {
        get => _selectedProjectId;
        set => SetProperty(ref _selectedProjectId, value);
    }

    public ProjectRecord? SelectedProject
        => string.IsNullOrWhiteSpace(_selectedProjectId)
            ? null
            : _availableProjects.FirstOrDefault(p => p.Id == _selectedProjectId);

    public string Title
    {
        get => _title;
        set => SetProperty(ref _title, value);
    }

    public string InitialPrompt
    {
        get => _initialPrompt;
        set => SetProperty(ref _initialPrompt, value);
    }

    public AgentProfileOption AgentProfile
    {
        get => _agentProfile;
        set => SetProperty(ref _agentProfile, value);
    }

    public NewThreadVisibilityChoice Visibility
    {
        get => _visibility;
        set
        {
            if (SetProperty(ref _visibility, value))
            {
                if (value == NewThreadVisibilityChoice.Shared && string.IsNullOrWhiteSpace(_selectedProjectId))
                {
                    SelectedProjectId = _availableProjects.FirstOrDefault()?.Id;
                }

                OnPropertyChanged(nameof(IsPrivateNoticeVisible));
            }
        }
    }

    /// <summary>Blank string strictly means Unlimited (R50: nullable budget, zero warnings).</summary>
    public string BudgetDollarsText
    {
        get => _budgetDollarsText;
        set => SetProperty(ref _budgetDollarsText, value);
    }

    /// <summary>True whenever Private visibility is selected, displaying mandatory bilingual D2 notice.</summary>
    public bool IsPrivateNoticeVisible => _visibility == NewThreadVisibilityChoice.Private;

    public bool IsSubmitting
    {
        get => _isSubmitting;
        private set => SetProperty(ref _isSubmitting, value);
    }

    public string? ValidationError
    {
        get => _validationError;
        private set => SetProperty(ref _validationError, value);
    }

    public string? SubmitError
    {
        get => _submitError;
        private set => SetProperty(ref _submitError, value);
    }

    public ThreadRecord? CreatedThread
    {
        get => _createdThread;
        private set => SetProperty(ref _createdThread, value);
    }

    public string GetPrivateNoticeTitle(GuildLocale locale) => WorkspaceL10n.Format(locale, "win.newThread.privateNotice.title");
    public string GetPrivateNoticeLead(GuildLocale locale) => WorkspaceL10n.Format(locale, "thread.visibility.privateNote");
    public string GetPrivateNoticeBody(GuildLocale locale) => WorkspaceL10n.Format(locale, "win.newThread.privateNotice.body");

    public static string BackendOverrideWireValue(AgentProfileOption option) => option switch
    {
        AgentProfileOption.Hermes => "hermes",
        AgentProfileOption.ClaudeCode => "claude_code",
        AgentProfileOption.Codex => "codex",
        AgentProfileOption.AcpAntigravity => "acp:antigravity",
        _ => string.Empty,
    };

    public string GetAgentProfileLabel(AgentProfileOption option, GuildLocale locale) => option switch
    {
        AgentProfileOption.ProjectDefault => WorkspaceL10n.Format(
            locale,
            "win.newThread.agent.projectDefault",
            ("backend", string.IsNullOrEmpty(SelectedProject?.DefaultBackend) ? "hermes" : SelectedProject.DefaultBackend)),
        AgentProfileOption.Hermes => WorkspaceL10n.Format(locale, "win.newThread.agent.hermes"),
        AgentProfileOption.ClaudeCode => WorkspaceL10n.Format(locale, "win.newThread.agent.claudeCode"),
        AgentProfileOption.Codex => WorkspaceL10n.Format(locale, "win.newThread.agent.codex"),
        AgentProfileOption.AcpAntigravity => WorkspaceL10n.Format(locale, "win.newThread.agent.acp"),
        _ => "hermes",
    };

    public (ThreadBudgetParseKind Kind, long? CapMicro) ParseBudget()
    {
        var trimmed = (_budgetDollarsText ?? string.Empty).Trim();
        if (string.IsNullOrEmpty(trimmed))
        {
            return (ThreadBudgetParseKind.Unlimited, null);
        }

        var norm = trimmed.StartsWith('$') ? trimmed[1..] : trimmed;
        if (!double.TryParse(norm, NumberStyles.Float, CultureInfo.InvariantCulture, out var dollars) || !double.IsFinite(dollars) || dollars <= 0)
        {
            return (ThreadBudgetParseKind.Invalid, null);
        }

        var micro = (long)Math.Round(dollars * 1_000_000.0);
        return micro > 0 ? (ThreadBudgetParseKind.CapMicro, micro) : (ThreadBudgetParseKind.Invalid, null);
    }

    public async Task LoadProjectsAsync(CancellationToken ct = default)
    {
        var projects = await _rpc.ListProjectsAsync(ct: ct).ConfigureAwait(false);
        _availableProjects = projects.ToImmutableArray();
        if (_visibility == NewThreadVisibilityChoice.Shared && string.IsNullOrWhiteSpace(_selectedProjectId))
        {
            SelectedProjectId = _availableProjects.FirstOrDefault()?.Id;
        }

        OnPropertyChanged(nameof(AvailableProjects));
    }

    public CreateThreadRequest? BuildRequest(GuildLocale locale, out string? error)
    {
        var trimmedTitle = (_title ?? string.Empty).Trim();
        if (string.IsNullOrEmpty(trimmedTitle))
        {
            error = WorkspaceL10n.Format(locale, "win.newThread.validation.titleRequired");
            return null;
        }

        var projId = (_selectedProjectId ?? string.Empty).Trim();
        if (_visibility == NewThreadVisibilityChoice.Shared && string.IsNullOrEmpty(projId))
        {
            error = WorkspaceL10n.Format(locale, "win.newThread.validation.projectRequired");
            return null;
        }

        var (budgetKind, _) = ParseBudget();
        if (budgetKind == ThreadBudgetParseKind.Invalid)
        {
            error = WorkspaceL10n.Format(locale, "win.newThread.validation.budgetInvalid");
            return null;
        }

        var req = new CreateThreadRequest
        {
            IdempotencyKey = _idempotencyKey,
            Visibility = _visibility == NewThreadVisibilityChoice.Private ? ThreadVisibility.Private : ThreadVisibility.Shared,
            Title = trimmedTitle,
            BackendOverride = BackendOverrideWireValue(_agentProfile),
        };
        if (!string.IsNullOrEmpty(projId))
        {
            req.ProjectId = projId;
        }

        var firstRepo = SelectedProject?.RepositoryIds.FirstOrDefault();
        if (!string.IsNullOrEmpty(firstRepo))
        {
            req.RepositoryId = firstRepo;
        }

        var trimmedPrompt = (_initialPrompt ?? string.Empty).Trim();
        if (!string.IsNullOrEmpty(trimmedPrompt))
        {
            req.FirstMessage = new SendMessageRequest
            {
                ClientMsgId = GuildUuidV7.Generate(),
                Text = trimmedPrompt,
                Mode = MessageMode.Queue,
            };
        }

        error = null;
        return req;
    }

    public async Task<ThreadRecord?> SubmitAsync(GuildLocale locale, CancellationToken ct = default)
    {
        ValidationError = null;
        SubmitError = null;

        var req = BuildRequest(locale, out var err);
        if (req is null)
        {
            ValidationError = err;
            return null;
        }

        IsSubmitting = true;
        try
        {
            var (created, _) = await _rpc.CreateThreadAsync(req, ct).ConfigureAwait(false);
            var (budgetKind, capMicro) = ParseBudget();
            if (budgetKind == ThreadBudgetParseKind.CapMicro && capMicro.HasValue)
            {
                // R50: only call SaveBudget when an explicit cap is entered; blank stays Unlimited.
                await _rpc.SaveThreadBudgetAsync(created.Id, capMicro.Value, ct).ConfigureAwait(false);
                created = created with { BudgetCapMicro = capMicro.Value };
            }

            CreatedThread = created;
            _idempotencyKey = GuildUuidV7.Generate();
            return created;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            SubmitError = ex.Message;
            return null;
        }
        finally
        {
            IsSubmitting = false;
        }
    }
}
