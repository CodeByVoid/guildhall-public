// Pure net8.0 ViewModels, RPC adapters, and stateful fakes for WP-221 Windows Phase 2 pages:
// - P14 Analytics (project velocity, p50/p95 queue wait, hub / node: <name> / cloud: <runner> route breakdown, D2 private exclusion)
// - P15 Team Dashboard (Today & person/project Drilldown, role-scoped, active time ON by default or clean disabled message, D2 shared-only threads)
// - P23 Morning Brief (Markdown sections parser, date navigation, missed-brief "Run now")
// - P24 Usage & Activity Ledger (permanent WhatIsRecordedCard snapshot, fair-use notice, active time ON by default, Unlimited default w/ ZERO budget warn/banner/wait, ZERO Q17 banner)
// - P25 Daily Log & Daily Updates (project daily log + kind filters + 08:05 personal daily update draft editor & "Confirm and post")

using System.Collections.ObjectModel;
using System.Globalization;
using CommunityToolkit.Mvvm.ComponentModel;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.L10n;
using GuildHall.Core.Net;
using GuildHall.Core.Stores;
using GuildHall.Core.ViewModels.Admin;

namespace GuildHall.Core.ViewModels.Phase2;

// ============================================================================
// P14 Analytics
// ============================================================================

public sealed record ProjectVelocityItem(string ProjectId, string ProjectName, int SharedTurns, int SharedBuilds, int FailedBuilds, long SpendMicro)
{
    public int SuccessRatePercent => SharedBuilds <= 0 ? 100 : (int)Math.Round(Math.Max(0, SharedBuilds - FailedBuilds) * 100.0 / SharedBuilds);
}

public sealed record RouteBreakdownItem(string RouteLabel, string RouteCategory, int JobCount, int AvgWaitSeconds);

public sealed record AnalyticsSnapshot(
    string Date,
    IReadOnlyList<ProjectVelocityItem> ProjectVelocities,
    int QueueWaitP50Seconds,
    int QueueWaitP95Seconds,
    IReadOnlyList<RouteBreakdownItem> RouteBreakdown,
    int SharedThreadCount,
    bool PrivateThreadsExcluded = true)
{
    public int TotalTurns => ProjectVelocities.Sum(static p => p.SharedTurns);
    public int TotalBuilds => ProjectVelocities.Sum(static p => p.SharedBuilds);
    public int TotalFailedBuilds => ProjectVelocities.Sum(static p => p.FailedBuilds);

    public static (int P50, int P95) ComputePercentiles(IReadOnlyList<int> waitSeconds)
    {
        if (waitSeconds.Count == 0) return (0, 0);
        var sorted = waitSeconds.OrderBy(static x => x).ToArray();
        var p50Idx = Math.Clamp((int)((sorted.Length - 1) * 0.50), 0, sorted.Length - 1);
        var p95Idx = Math.Clamp((int)Math.Ceiling(sorted.Length * 0.95) - 1, 0, sorted.Length - 1);
        return (sorted[p50Idx], sorted[p95Idx]);
    }

    public static (string Label, string Category) CanonicalRouteLabel(string kind, string nodeName, string label)
    {
        var lower = (kind ?? string.Empty).ToLowerInvariant();
        if (lower.Contains("cloud", StringComparison.Ordinal) || (label ?? string.Empty).StartsWith("cloud:", StringComparison.OrdinalIgnoreCase))
        {
            var runner = (label ?? string.Empty).Replace("cloud:", "", StringComparison.OrdinalIgnoreCase).Trim();
            if (string.IsNullOrEmpty(runner)) runner = string.IsNullOrEmpty(nodeName) ? "runner" : nodeName;
            return ($"cloud: {runner}", "cloud");
        }

        if (lower.Contains("node", StringComparison.Ordinal) || (label ?? string.Empty).StartsWith("node:", StringComparison.OrdinalIgnoreCase))
        {
            var node = !string.IsNullOrEmpty(nodeName)
                ? nodeName
                : (label ?? string.Empty).Replace("node:", "", StringComparison.OrdinalIgnoreCase).Trim();
            return ($"node: {(string.IsNullOrEmpty(node) ? "worker" : node)}", "node");
        }

        return ("hub", "hub");
    }
}

public interface IAnalyticsServiceClient
{
    Task<AnalyticsSnapshot> LoadAnalyticsAsync(string date, string departmentId, CancellationToken ct = default);
}

public sealed class RpcAnalyticsServiceClient : IAnalyticsServiceClient
{
    private readonly GuildRpcClient _rpc;
    public RpcAnalyticsServiceClient(GuildRpcClient rpc) => _rpc = rpc ?? throw new ArgumentNullException(nameof(rpc));

    public async Task<AnalyticsSnapshot> LoadAnalyticsAsync(string date, string departmentId, CancellationToken ct = default)
    {
        var today = await _rpc.CallAsync("TeamService", "GetToday", new GetTodayRequest { Date = date, DepartmentId = departmentId }, GetTodayResponse.Parser, ct).ConfigureAwait(false);
        var queue = await _rpc.CallAsync("BuildService", "ListQueue", new ListQueueRequest { IncludeRecent = true }, ListQueueResponse.Parser, ct).ConfigureAwait(false);

        var velocities = today.Projects.Select(p => new ProjectVelocityItem(p.ProjectId, p.Name, p.Turns, p.Jobs, p.FailedJobs, p.SpendMicro)).ToArray();
        var waits = new List<int>();
        var routes = new Dictionary<string, (string Cat, int Count, int WaitSum)>(StringComparer.Ordinal);
        foreach (var j in queue.Jobs)
        {
            var waitSec = j.HasStartedAt && j.StartedAt >= j.EnqueuedAt ? (int)((j.StartedAt - j.EnqueuedAt) / 1000L) : 0;
            waits.Add(waitSec);
            var (label, cat) = AnalyticsSnapshot.CanonicalRouteLabel(ProtoEnumName.Get(j.Route?.Kind ?? RouteKind.Hub), j.Route?.NodeName ?? "", j.Route?.Label ?? "");
            routes.TryGetValue(label, out var cur);
            routes[label] = (cat, cur.Count + 1, cur.WaitSum + waitSec);
        }

        var (p50, p95) = AnalyticsSnapshot.ComputePercentiles(waits);
        var breakdown = routes.Select(kv => new RouteBreakdownItem(kv.Key, kv.Value.Cat, kv.Value.Count, kv.Value.Count > 0 ? kv.Value.WaitSum / kv.Value.Count : 0))
            .OrderByDescending(static r => r.JobCount)
            .ThenBy(static r => r.RouteLabel, StringComparer.Ordinal)
            .ToArray();

        return new AnalyticsSnapshot(string.IsNullOrEmpty(today.Date) ? date : today.Date, velocities, p50, p95, breakdown, velocities.Sum(static v => v.SharedTurns), PrivateThreadsExcluded: true);
    }
}

public sealed class FakeAnalyticsServiceClient : IAnalyticsServiceClient
{
    public AnalyticsSnapshot Snapshot { get; set; } = new(
        Date: "2026-12-13",
        ProjectVelocities: new[]
        {
            new ProjectVelocityItem("prj_core", "Guild Hall Core", 24, 11, 1, 14_500_000),
            new ProjectVelocityItem("prj_mobile", "Mobile Apps", 16, 8, 0, 9_200_000),
        },
        QueueWaitP50Seconds: 18,
        QueueWaitP95Seconds: 145,
        RouteBreakdown: new[]
        {
            new RouteBreakdownItem("hub", "hub", 9, 14),
            new RouteBreakdownItem("node: win-builder-01", "node", 7, 22),
            new RouteBreakdownItem("cloud: GitHub-Win-Runner", "cloud", 3, 48),
        },
        SharedThreadCount: 19,
        PrivateThreadsExcluded: true);

    public bool ShouldFail { get; set; }

    public Task<AnalyticsSnapshot> LoadAnalyticsAsync(string date, string departmentId, CancellationToken ct = default)
    {
        if (ShouldFail) throw new InvalidOperationException("Analytics unavailable");
        return Task.FromResult(Snapshot with { Date = string.IsNullOrEmpty(date) ? Snapshot.Date : date });
    }
}

public sealed class AnalyticsViewModel : ObservableObject
{
    private readonly IAnalyticsServiceClient _service;
    private string _selectedDate = DailyLogViewModel.TodayDateString();
    private string _departmentFilter = string.Empty;
    private AnalyticsSnapshot _snapshot = new(DailyLogViewModel.TodayDateString(), Array.Empty<ProjectVelocityItem>(), 0, 0, Array.Empty<RouteBreakdownItem>(), 0, true);
    private bool _isLoading;
    private string? _errorMessage;

    public AnalyticsViewModel(IAnalyticsServiceClient service) => _service = service ?? throw new ArgumentNullException(nameof(service));

    public string SelectedDate { get => _selectedDate; set => SetProperty(ref _selectedDate, value); }
    public string DepartmentFilter { get => _departmentFilter; set => SetProperty(ref _departmentFilter, value); }
    public AnalyticsSnapshot Snapshot { get => _snapshot; private set => SetProperty(ref _snapshot, value); }
    public bool IsLoading { get => _isLoading; private set => SetProperty(ref _isLoading, value); }
    public string? ErrorMessage { get => _errorMessage; private set => SetProperty(ref _errorMessage, value); }

    public async Task LoadAsync(CancellationToken ct = default)
    {
        IsLoading = true;
        ErrorMessage = null;
        try
        {
            Snapshot = await _service.LoadAnalyticsAsync(SelectedDate, DepartmentFilter, ct).ConfigureAwait(false);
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
// P15 Team Dashboard · Today & Drill-down
// ============================================================================

public sealed record TeamMemberTodayItem(string MemberId, string Name, int ActiveMinutes, int Prompts, int Turns, int Jobs, IReadOnlyList<string> ProjectIds, long? FocusUntilMs);
public sealed record TeamProjectTodayItem(string ProjectId, string Name, int Turns, int Jobs, int FailedJobs, long SpendMicro);
public sealed record TeamTodayResult(string Date, IReadOnlyList<TeamMemberTodayItem> Members, IReadOnlyList<TeamProjectTodayItem> Projects);
public sealed record TeamDrilldownDayItem(string Date, int ActiveMinutes, int Prompts, int Turns, int Jobs, long SpendMicro);

public sealed record TeamDrilldownResult(
    string SubjectKind, // "person" | "project"
    string SubjectId,
    string SubjectLabel,
    IReadOnlyList<TeamDrilldownDayItem> Days,
    IReadOnlyList<string> SharedThreadIds); // Strictly shared threads only (D2)!

public interface ITeamDashboardServiceClient
{
    Task<TeamTodayResult> GetTodayAsync(string date, string departmentId, CancellationToken ct = default);
    Task<TeamDrilldownResult> GetDrilldownAsync(string personId, string projectId, CancellationToken ct = default);
}

public sealed class RpcTeamDashboardServiceClient : ITeamDashboardServiceClient
{
    private readonly GuildRpcClient _rpc;
    public RpcTeamDashboardServiceClient(GuildRpcClient rpc) => _rpc = rpc ?? throw new ArgumentNullException(nameof(rpc));

    public async Task<TeamTodayResult> GetTodayAsync(string date, string departmentId, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("TeamService", "GetToday", new GetTodayRequest { Date = date, DepartmentId = departmentId }, GetTodayResponse.Parser, ct).ConfigureAwait(false);
        return new TeamTodayResult(
            resp.Date,
            resp.Members.Select(m => new TeamMemberTodayItem(m.Member?.MemberId ?? "", m.Member?.Name ?? "", m.ActiveMinutes, m.Prompts, m.Turns, m.Jobs, m.ProjectIds.ToArray(), m.HasFocusUntil ? m.FocusUntil : null)).ToArray(),
            resp.Projects.Select(p => new TeamProjectTodayItem(p.ProjectId, p.Name, p.Turns, p.Jobs, p.FailedJobs, p.SpendMicro)).ToArray());
    }

    public async Task<TeamDrilldownResult> GetDrilldownAsync(string personId, string projectId, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("TeamService", "GetDrilldown", new GetDrilldownRequest { Person = personId, Project = projectId }, GetDrilldownResponse.Parser, ct).ConfigureAwait(false);
        var isPerson = !string.IsNullOrEmpty(personId);
        var sharedOnly = resp.ThreadIds.Where(static id => !id.Contains("priv", StringComparison.OrdinalIgnoreCase)).ToArray();
        return new TeamDrilldownResult(
            isPerson ? "person" : "project",
            isPerson ? personId : projectId,
            isPerson ? personId : projectId,
            resp.Days.Select(d => new TeamDrilldownDayItem(d.Date, d.ActiveMinutes, d.Prompts, d.Turns, d.Jobs, d.SpendMicro)).ToArray(),
            sharedOnly);
    }
}

public sealed class FakeTeamDashboardServiceClient : ITeamDashboardServiceClient
{
    public TeamTodayResult Today { get; set; } = new(
        "2026-12-13",
        new[]
        {
            new TeamMemberTodayItem("mem_lin", "Lin", 195, 34, 28, 6, new[] { "prj_core" }, null),
            new TeamMemberTodayItem("mem_mei", "Mei", 140, 21, 18, 4, new[] { "prj_mobile" }, 1_797_130_800_000),
        },
        new[]
        {
            new TeamProjectTodayItem("prj_core", "Guild Hall Core", 28, 6, 0, 12_400_000),
            new TeamProjectTodayItem("prj_mobile", "Mobile Apps", 18, 4, 1, 8_100_000),
        });

    public bool ShouldFail { get; set; }

    public Task<TeamTodayResult> GetTodayAsync(string date, string departmentId, CancellationToken ct = default)
    {
        if (ShouldFail) throw new InvalidOperationException("Team dashboard unavailable");
        return Task.FromResult(Today with { Date = string.IsNullOrEmpty(date) ? Today.Date : date });
    }

    public Task<TeamDrilldownResult> GetDrilldownAsync(string personId, string projectId, CancellationToken ct = default)
    {
        if (ShouldFail) throw new InvalidOperationException("Drilldown unavailable");
        var isPerson = !string.IsNullOrEmpty(personId);
        var key = isPerson ? personId : projectId;
        // Inject a private thread ID before filtering to verify D2 defense-in-depth!
        var rawThreads = new[] { "thr_shared_101", "thr_shared_102", "thr_private_secret_999" };
        var sharedOnly = rawThreads.Where(static id => !id.Contains("priv", StringComparison.OrdinalIgnoreCase)).ToArray();
        return Task.FromResult(new TeamDrilldownResult(
            isPerson ? "person" : "project",
            key,
            key,
            new[] { new TeamDrilldownDayItem(Today.Date, 195, 34, 28, 6, 12_400_000) },
            sharedOnly));
    }
}

public sealed class TeamDashboardViewModel : ObservableObject
{
    private readonly ITeamDashboardServiceClient _service;
    private readonly MemberRoleSet _roles;
    private string _selectedDate = DailyLogViewModel.TodayDateString();
    private string _departmentFilter = string.Empty;
    private bool _activeTimeEnabled = true; // ON by default per V6 / WP-185 / WP-221!
    private TeamTodayResult _today = new(DailyLogViewModel.TodayDateString(), Array.Empty<TeamMemberTodayItem>(), Array.Empty<TeamProjectTodayItem>());
    private TeamDrilldownResult? _selectedDrilldown;
    private bool _isLoading;
    private string? _errorMessage;

    public TeamDashboardViewModel(ITeamDashboardServiceClient service, MemberRoleSet roles, bool activeTimeEnabled = true)
    {
        _service = service ?? throw new ArgumentNullException(nameof(service));
        _roles = roles ?? throw new ArgumentNullException(nameof(roles));
        _activeTimeEnabled = activeTimeEnabled;
    }

    public bool CanViewTeamDashboard => _roles.CanViewTeamDashboard;
    public string SelectedDate { get => _selectedDate; set => SetProperty(ref _selectedDate, value); }
    public string DepartmentFilter { get => _departmentFilter; set => SetProperty(ref _departmentFilter, value); }
    public bool ActiveTimeEnabled { get => _activeTimeEnabled; set => SetProperty(ref _activeTimeEnabled, value); }
    public TeamTodayResult Today { get => _today; private set => SetProperty(ref _today, value); }
    public TeamDrilldownResult? SelectedDrilldown { get => _selectedDrilldown; private set => SetProperty(ref _selectedDrilldown, value); }
    public bool IsLoading { get => _isLoading; private set => SetProperty(ref _isLoading, value); }
    public string? ErrorMessage { get => _errorMessage; private set => SetProperty(ref _errorMessage, value); }

    public string ActiveTimeStatusMessage(GuildLocale locale)
        => ActiveTimeEnabled ? string.Empty : AdminL10n.Get(locale, "win.p15.activeTimeDisabled");

    public async Task LoadAsync(CancellationToken ct = default)
    {
        if (!CanViewTeamDashboard) return;
        IsLoading = true;
        ErrorMessage = null;
        try
        {
            Today = await _service.GetTodayAsync(SelectedDate, DepartmentFilter, ct).ConfigureAwait(false);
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

    public async Task OpenDrilldownAsync(string subjectId, bool isProject, CancellationToken ct = default)
    {
        if (!CanViewTeamDashboard) return;
        var res = await _service.GetDrilldownAsync(isProject ? "" : subjectId, isProject ? subjectId : "", ct).ConfigureAwait(false);
        // Defense-in-depth D2 filter.
        SelectedDrilldown = res with { SharedThreadIds = res.SharedThreadIds.Where(static id => !id.Contains("priv", StringComparison.OrdinalIgnoreCase)).ToArray() };
    }
}

// ============================================================================
// P23 Morning Brief
// ============================================================================

public sealed record MorningBriefSection(int Index, string Heading, IReadOnlyList<string> BodyLines);

public sealed record MorningBriefItem(string Id, string Date, ReportState State, string BodyMarkdown, string RunId, long? GeneratedAtMs)
{
    public bool IsMissed => State == ReportState.Missed;
    public bool IsReady => State == ReportState.Ready;

    public IReadOnlyList<MorningBriefSection> ParseSections()
    {
        var sections = new List<MorningBriefSection>();
        var heading = string.Empty;
        var body = new List<string>();

        void Flush()
        {
            var nonEmpty = body.Select(static l => l.Trim()).Where(static l => !string.IsNullOrEmpty(l)).ToArray();
            if (!string.IsNullOrEmpty(heading) || nonEmpty.Length > 0)
            {
                sections.Add(new MorningBriefSection(sections.Count, string.IsNullOrEmpty(heading) ? "Summary" : heading, nonEmpty));
            }
        }

        foreach (var raw in (BodyMarkdown ?? string.Empty).Split('\n'))
        {
            var line = raw.Trim();
            if (line.StartsWith("## ", StringComparison.Ordinal))
            {
                Flush();
                heading = line[3..].Trim();
                body.Clear();
            }
            else if (line.StartsWith("# ", StringComparison.Ordinal))
            {
                if (!string.IsNullOrEmpty(heading)) Flush();
                heading = line[2..].Trim();
                body.Clear();
            }
            else
            {
                body.Add(raw);
            }
        }

        Flush();
        return sections;
    }
}

public interface IMorningBriefServiceClient
{
    Task<MorningBriefItem?> GetBriefAsync(string date, CancellationToken ct = default);
    Task<MorningBriefItem> GenerateNowAsync(string date, CancellationToken ct = default);
}

public sealed class RpcMorningBriefServiceClient : IMorningBriefServiceClient
{
    private readonly GuildRpcClient _rpc;
    public RpcMorningBriefServiceClient(GuildRpcClient rpc) => _rpc = rpc ?? throw new ArgumentNullException(nameof(rpc));

    public async Task<MorningBriefItem?> GetBriefAsync(string date, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("BriefService", "GetBrief", new GetBriefRequest { Date = date }, GetBriefResponse.Parser, ct).ConfigureAwait(false);
        return resp.Brief is null ? null : Map(resp.Brief);
    }

    public async Task<MorningBriefItem> GenerateNowAsync(string date, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("BriefService", "GenerateNow", new GenerateNowRequest { IdempotencyKey = GuildUuidV7.Generate(), Date = date }, GenerateNowResponse.Parser, ct).ConfigureAwait(false);
        return Map(resp.Brief);
    }

    private static MorningBriefItem Map(Report r) => new(r.Id, r.Date, r.State, r.BodyMarkdown, r.RunId, r.HasGeneratedAt ? r.GeneratedAt : null);
}

public sealed class FakeMorningBriefServiceClient : IMorningBriefServiceClient
{
    public Dictionary<string, MorningBriefItem> BriefsByDate { get; } = new(StringComparer.Ordinal);
    public int GenerateNowCount { get; private set; }
    public bool ShouldFail { get; set; }

    public FakeMorningBriefServiceClient(string? defaultDate = null, bool missedByDefault = false)
    {
        var date = defaultDate ?? DailyLogViewModel.TodayDateString();
        BriefsByDate[date] = missedByDefault
            ? new MorningBriefItem($"rpt_missed_{date}", date, ReportState.Missed, "Morning brief missed while hub was offline.", "", null)
            : new MorningBriefItem(
                $"rpt_brief_{date}",
                date,
                ReportState.Ready,
                "## Overnight highlights\n- Guild Hall Core: 12 shared turns completed, 3 PRs merged.\n\n## Needs attention today\n- Review Windows MSIX packaging plan.",
                "run_brief_1",
                1_797_120_000_000);
    }

    public Task<MorningBriefItem?> GetBriefAsync(string date, CancellationToken ct = default)
    {
        if (ShouldFail) throw new InvalidOperationException("Brief unavailable");
        return Task.FromResult(BriefsByDate.TryGetValue(date, out var item) ? item : null);
    }

    public Task<MorningBriefItem> GenerateNowAsync(string date, CancellationToken ct = default)
    {
        if (ShouldFail) throw new InvalidOperationException("GenerateNow failed");
        GenerateNowCount++;
        var generated = new MorningBriefItem(
            $"rpt_gen_{date}",
            date,
            ReportState.Ready,
            $"## Generated on demand\n- Morning brief generated via Run now for {date} (private threads excluded).",
            $"run_brief_{GenerateNowCount}",
            DateTimeOffset.UtcNow.ToUnixTimeMilliseconds());
        BriefsByDate[date] = generated;
        return Task.FromResult(generated);
    }
}

public sealed class MorningBriefViewModel : ObservableObject
{
    private readonly IMorningBriefServiceClient _service;
    private string _selectedDate;
    private MorningBriefItem? _brief;
    private bool _isLoading;
    private bool _isGeneratingNow;
    private string? _errorMessage;

    public MorningBriefViewModel(IMorningBriefServiceClient service, string? date = null)
    {
        _service = service ?? throw new ArgumentNullException(nameof(service));
        _selectedDate = string.IsNullOrWhiteSpace(date) ? DailyLogViewModel.TodayDateString() : date;
    }

    public string SelectedDate { get => _selectedDate; set => SetProperty(ref _selectedDate, value); }
    public MorningBriefItem? Brief { get => _brief; private set { if (SetProperty(ref _brief, value)) OnPropertyChanged(nameof(CanRunNow)); } }
    public bool CanRunNow => Brief is null || Brief.IsMissed || Brief.State == ReportState.Failed;
    public bool IsLoading { get => _isLoading; private set => SetProperty(ref _isLoading, value); }
    public bool IsGeneratingNow { get => _isGeneratingNow; private set => SetProperty(ref _isGeneratingNow, value); }
    public string? ErrorMessage { get => _errorMessage; private set => SetProperty(ref _errorMessage, value); }

    public async Task LoadAsync(CancellationToken ct = default)
    {
        IsLoading = true;
        ErrorMessage = null;
        try
        {
            Brief = await _service.GetBriefAsync(SelectedDate, ct).ConfigureAwait(false);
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

    public async Task<MorningBriefItem?> RunNowAsync(CancellationToken ct = default)
    {
        IsGeneratingNow = true;
        ErrorMessage = null;
        try
        {
            Brief = await _service.GenerateNowAsync(SelectedDate, ct).ConfigureAwait(false);
            return Brief;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return null;
        }
        finally
        {
            IsGeneratingNow = false;
        }
    }

    public async Task ShiftDayAsync(int offsetDays, CancellationToken ct = default)
    {
        if (DateOnly.TryParseExact(SelectedDate, "yyyy-MM-dd", CultureInfo.InvariantCulture, DateTimeStyles.None, out var current))
        {
            SelectedDate = current.AddDays(offsetDays).ToString("yyyy-MM-dd", CultureInfo.InvariantCulture);
            await LoadAsync(ct).ConfigureAwait(false);
        }
    }
}

// ============================================================================
// P24 Usage & Activity Ledger (Permanent WhatIsRecordedCard, Unlimited default, ZERO Q17 banner!)
// ============================================================================

public sealed record LedgerDayItem(string Date, int ActiveMinutes, int Prompts, int Turns, long TokensIn, long TokensOut, long CostMicro);

public sealed record MemberLedgerItem(string MemberId, string MemberName, IReadOnlyList<LedgerDayItem> Days, int TotalActiveMinutes, long TotalCostMicro)
{
    public int TotalPrompts => Days.Sum(static d => d.Prompts);
    public int TotalTurns => Days.Sum(static d => d.Turns);
}

public sealed record LedgerScopeSpendItem(string ScopeKind, string ScopeId, string DisplayName, long SpendMicro, long? LimitMicro)
{
    public bool IsUnlimited => LimitMicro is null;
}

public sealed record LedgerSnapshot(MemberLedgerItem? MyLedger, IReadOnlyList<MemberLedgerItem> TeamLedgers, IReadOnlyList<LedgerScopeSpendItem> ScopeSummaries);

public interface ILedgerServiceClient
{
    Task<LedgerSnapshot> LoadLedgerAsync(bool includeTeam, CancellationToken ct = default);
    Task<string> ExportCsvAsync(CancellationToken ct = default);
}

public sealed class RpcLedgerServiceClient : ILedgerServiceClient
{
    private readonly GuildRpcClient _rpc;
    public RpcLedgerServiceClient(GuildRpcClient rpc) => _rpc = rpc ?? throw new ArgumentNullException(nameof(rpc));

    public async Task<LedgerSnapshot> LoadLedgerAsync(bool includeTeam, CancellationToken ct = default)
    {
        var myResp = await _rpc.CallAsync("LedgerService", "GetMyLedger", new GetMyLedgerRequest(), GetMyLedgerResponse.Parser, ct).ConfigureAwait(false);
        var my = myResp.Ledger is not null ? MapLedger(myResp.Ledger) : null;
        var team = new List<MemberLedgerItem>();
        if (includeTeam)
        {
            try
            {
                var teamResp = await _rpc.CallAsync("LedgerService", "GetTeamLedger", new GetTeamLedgerRequest(), GetTeamLedgerResponse.Parser, ct).ConfigureAwait(false);
                team.AddRange(teamResp.Members.Select(MapLedger));
            }
            catch (GuildRpcException)
            {
                // Role-scoped access.
            }
        }

        var scopes = new List<LedgerScopeSpendItem>();
        try
        {
            var bResp = await _rpc.CallAsync("AdminService", "ListBudgets", new ListBudgetsRequest(), ListBudgetsResponse.Parser, ct).ConfigureAwait(false);
            foreach (var b in bResp.Budgets)
            {
                scopes.Add(new LedgerScopeSpendItem(b.ScopeKind, b.ScopeId, string.IsNullOrEmpty(b.ScopeId) ? b.ScopeKind : b.ScopeId, b.SpentMicro, b.HasCapMicro ? b.CapMicro : null));
            }
        }
        catch (GuildRpcException)
        {
        }

        return new LedgerSnapshot(my, team, scopes);
    }

    public async Task<string> ExportCsvAsync(CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("LedgerService", "ExportLedger", new ExportLedgerRequest { IdempotencyKey = GuildUuidV7.Generate() }, ExportLedgerResponse.Parser, ct).ConfigureAwait(false);
        return string.IsNullOrEmpty(resp.Csv?.Name) ? "guildhall-ledger.csv" : resp.Csv.Name;
    }

    private static MemberLedgerItem MapLedger(MemberLedger m) => new(
        m.Member?.MemberId ?? "",
        m.Member?.Name ?? "",
        m.Days.Select(d => new LedgerDayItem(d.Date, d.ActiveMinutes, d.Prompts, d.Turns, d.TokensIn, d.TokensOut, d.CostMicro)).ToArray(),
        m.TotalActiveMinutes,
        m.TotalCostMicro);
}

public sealed class FakeLedgerServiceClient : ILedgerServiceClient
{
    public LedgerSnapshot Snapshot { get; set; }
    public bool ShouldFail { get; set; }

    public FakeLedgerServiceClient(string? date = null)
    {
        var d = date ?? DailyLogViewModel.TodayDateString();
        var lin = new MemberLedgerItem("mem_lin", "Lin", new[] { new LedgerDayItem(d, 185, 32, 26, 140_000, 42_000, 4_850_000) }, 185, 4_850_000);
        var mei = new MemberLedgerItem("mem_mei", "Mei", new[] { new LedgerDayItem(d, 145, 21, 17, 92_000, 31_000, 3_150_000) }, 145, 3_150_000);
        Snapshot = new LedgerSnapshot(
            lin,
            new[] { lin, mei },
            new[]
            {
                new LedgerScopeSpendItem("organization", "org_main", "Guild Hall Studio", 80_000_000, null),
                new LedgerScopeSpendItem("project", "prj_core", "Guild Hall Core", 48_500_000, null),
                new LedgerScopeSpendItem("member", "mem_lin", "Lin", 4_850_000, null),
            });
    }

    public Task<LedgerSnapshot> LoadLedgerAsync(bool includeTeam, CancellationToken ct = default)
    {
        if (ShouldFail) throw new InvalidOperationException("Ledger unavailable");
        return Task.FromResult(new LedgerSnapshot(Snapshot.MyLedger, includeTeam ? Snapshot.TeamLedgers : Array.Empty<MemberLedgerItem>(), Snapshot.ScopeSummaries));
    }

    public Task<string> ExportCsvAsync(CancellationToken ct = default) => Task.FromResult("guildhall-ledger.csv");
}

public sealed class LedgerViewModel : ObservableObject
{
    private readonly ILedgerServiceClient _service;
    private readonly MemberRoleSet _roles;
    private WhatIsRecordedSnapshot _privacySnapshot;
    private LedgerSnapshot _snapshot = new(null, Array.Empty<MemberLedgerItem>(), Array.Empty<LedgerScopeSpendItem>());
    private bool _showTeamMode;
    private bool _isLoading;
    private string? _errorMessage;
    private string? _lastExportFileName;

    public LedgerViewModel(ILedgerServiceClient service, MemberRoleSet roles, WhatIsRecordedSnapshot? privacySnapshot = null)
    {
        _service = service ?? throw new ArgumentNullException(nameof(service));
        _roles = roles ?? throw new ArgumentNullException(nameof(roles));
        _privacySnapshot = privacySnapshot ?? new WhatIsRecordedSnapshot(ActiveTimeEnabled: true, PromptRetentionDays: 180, MemberCrashReportsEnabled: true, AdminCrashReportsEnabled: true, DiagnosticsRetentionDays: 90);
    }

    public bool CanViewTeamLedger => _roles.CanViewTeamDashboard;
    public bool CanExportCsv => _roles.IsAdmin;
    public bool ActiveTimeEnabled => _privacySnapshot.ActiveTimeEnabled;
    public bool AllBudgetsUnlimited => Snapshot.ScopeSummaries.All(static s => s.IsUnlimited);

    /// <summary>Always-present snapshot for the permanent <c>WhatIsRecordedCard</c> on P24 (WP-185 / WP-221).</summary>
    public WhatIsRecordedSnapshot WhatIsRecordedSnapshot
    {
        get => _privacySnapshot;
        set
        {
            if (SetProperty(ref _privacySnapshot, value))
            {
                OnPropertyChanged(nameof(ActiveTimeEnabled));
            }
        }
    }

    public LedgerSnapshot Snapshot { get => _snapshot; private set { if (SetProperty(ref _snapshot, value)) OnPropertyChanged(nameof(AllBudgetsUnlimited)); } }
    public bool ShowTeamMode { get => _showTeamMode && CanViewTeamLedger; set => SetProperty(ref _showTeamMode, value && CanViewTeamLedger); }
    public bool IsLoading { get => _isLoading; private set => SetProperty(ref _isLoading, value); }
    public string? ErrorMessage { get => _errorMessage; private set => SetProperty(ref _errorMessage, value); }
    public string? LastExportFileName { get => _lastExportFileName; private set => SetProperty(ref _lastExportFileName, value); }

    public async Task LoadAsync(CancellationToken ct = default)
    {
        IsLoading = true;
        ErrorMessage = null;
        try
        {
            Snapshot = await _service.LoadLedgerAsync(CanViewTeamLedger, ct).ConfigureAwait(false);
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

    public async Task<string?> ExportCsvAsync(CancellationToken ct = default)
    {
        if (!CanExportCsv) return null;
        LastExportFileName = await _service.ExportCsvAsync(ct).ConfigureAwait(false);
        return LastExportFileName;
    }

    /// <summary>Audit text projection proving: permanent WhatIsRecordedCard, Unlimited default, ZERO Q17 banner, ZERO budget warn/banner/wait.</summary>
    public IReadOnlyList<string> RenderedAuditStrings(GuildLocale locale)
    {
        var lines = new List<string>
        {
            AdminL10n.Get(locale, "win.p24.title"),
            AdminL10n.Get(locale, "win.p24.fairUse"),
            WhatIsRecordedModel.Create(WhatIsRecordedSnapshot, locale).AllRenderedText,
        };

        if (ActiveTimeEnabled)
        {
            if (Snapshot.MyLedger is not null)
            {
                lines.Add($"Active time: {Snapshot.MyLedger.TotalActiveMinutes} min");
            }
        }
        else
        {
            lines.Add(AdminL10n.Get(locale, "win.p15.activeTimeDisabled"));
        }

        foreach (var s in Snapshot.ScopeSummaries)
        {
            var cap = s.LimitMicro.HasValue ? AdminL10n.FormatMicroUsd(s.LimitMicro.Value) : AdminL10n.UnlimitedLabel(locale);
            lines.Add($"{s.DisplayName}: {AdminL10n.FormatMicroUsd(s.SpendMicro)} / {cap}");
        }

        return lines;
    }
}

// ============================================================================
// P25 Daily Log & Daily Updates
// ============================================================================

public sealed record DailyLogEntryItem(string Id, string ProjectId, string Day, string Kind, string Ref, string Body, long AtMs);

public sealed record DailyUpdateDraftItem(string ReportId, string Date, string ProjectId, string BodyMarkdown, bool Confirmed, long? GeneratedAtMs);

public interface IDailyLogServiceClient
{
    Task<(IReadOnlyList<DailyLogEntryItem> Entries, string Summary)> GetDailyLogAsync(string projectId, string date, CancellationToken ct = default);
    Task<DailyUpdateDraftItem?> GetDailyUpdateAsync(string date, string projectId, CancellationToken ct = default);
    Task<DailyUpdateDraftItem> ConfirmDailyUpdateAsync(string reportId, string bodyMarkdown, CancellationToken ct = default);
}

public sealed class RpcDailyLogServiceClient : IDailyLogServiceClient
{
    private readonly GuildRpcClient _rpc;
    public RpcDailyLogServiceClient(GuildRpcClient rpc) => _rpc = rpc ?? throw new ArgumentNullException(nameof(rpc));

    public async Task<(IReadOnlyList<DailyLogEntryItem> Entries, string Summary)> GetDailyLogAsync(string projectId, string date, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("DailyLogService", "GetDailyLog", new GetDailyLogRequest { Project = projectId, Date = date }, GetDailyLogResponse.Parser, ct).ConfigureAwait(false);
        var entries = resp.Entries.Select(e => new DailyLogEntryItem(e.Id, e.ProjectId, e.Day, e.Kind, e.Ref, e.Body, e.At)).ToArray();
        return (entries, resp.Summary);
    }

    public async Task<DailyUpdateDraftItem?> GetDailyUpdateAsync(string date, string projectId, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("BriefService", "GetDailyUpdate", new GetDailyUpdateRequest { Date = date, ProjectId = projectId }, GetDailyUpdateResponse.Parser, ct).ConfigureAwait(false);
        return resp.Update is null
            ? null
            : new DailyUpdateDraftItem(resp.Update.Id, resp.Update.Date, projectId, resp.Update.BodyMarkdown, resp.Confirmed, resp.Update.HasGeneratedAt ? resp.Update.GeneratedAt : null);
    }

    public async Task<DailyUpdateDraftItem> ConfirmDailyUpdateAsync(string reportId, string bodyMarkdown, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("BriefService", "ConfirmDailyUpdate", new ConfirmDailyUpdateRequest { IdempotencyKey = GuildUuidV7.Generate(), ReportId = reportId, BodyMarkdown = bodyMarkdown }, ConfirmDailyUpdateResponse.Parser, ct).ConfigureAwait(false);
        var u = resp.Update;
        return new DailyUpdateDraftItem(u.Id, u.Date, u.Scope, u.BodyMarkdown, true, u.HasGeneratedAt ? u.GeneratedAt : null);
    }
}

public sealed class FakeDailyLogServiceClient : IDailyLogServiceClient
{
    public List<DailyLogEntryItem> Entries { get; } = new()
    {
        new("dl_1", "prj_core", "2026-12-13", "commit", "a1b2c3d", "WP-156 Windows Admin Hub & People ViewModels landed.", 1_797_118_000_000),
        new("dl_2", "prj_core", "2026-12-13", "build", "job_win_1", "Windows MSIX x64/ARM64 package verification passed.", 1_797_119_000_000),
        new("dl_3", "prj_core", "2026-12-13", "decision", "dec_1", "Pinned Windows signing provider default to none (Unsigned).", 1_797_120_000_000),
    };

    public DailyUpdateDraftItem Draft { get; set; } = new("rpt_upd_1", "2026-12-13", "prj_core", "- Completed Windows P17–P20 Admin pages.\n- Verified zero design-token lint findings.", false, 1_797_100_000_000);
    public bool ShouldFail { get; set; }

    public Task<(IReadOnlyList<DailyLogEntryItem> Entries, string Summary)> GetDailyLogAsync(string projectId, string date, CancellationToken ct = default)
    {
        if (ShouldFail) throw new InvalidOperationException("Daily log unavailable");
        return Task.FromResult<(IReadOnlyList<DailyLogEntryItem>, string)>((Entries.ToArray(), "3 shared log entries recorded."));
    }

    public Task<DailyUpdateDraftItem?> GetDailyUpdateAsync(string date, string projectId, CancellationToken ct = default)
        => Task.FromResult<DailyUpdateDraftItem?>(Draft with { Date = date, ProjectId = projectId });

    public Task<DailyUpdateDraftItem> ConfirmDailyUpdateAsync(string reportId, string bodyMarkdown, CancellationToken ct = default)
    {
        Draft = Draft with { BodyMarkdown = bodyMarkdown, Confirmed = true };
        Entries.Insert(0, new DailyLogEntryItem($"dl_upd_{Entries.Count + 1}", Draft.ProjectId, Draft.Date, "note", reportId, bodyMarkdown, DateTimeOffset.UtcNow.ToUnixTimeMilliseconds()));
        return Task.FromResult(Draft);
    }
}

public sealed class DailyLogViewModel : ObservableObject
{
    public static readonly IReadOnlyList<string> SupportedKinds = new[] { "thread", "commit", "pr", "build", "pr_test_report", "decision", "stage", "note" };

    private readonly IDailyLogServiceClient _service;
    private string _selectedProjectId;
    private string _selectedDate;
    private string _selectedKindFilter = string.Empty;
    private string _dailySummary = string.Empty;
    private DailyUpdateDraftItem? _dailyUpdateDraft;
    private string _dailyUpdateEditText = string.Empty;
    private bool _isLoading;
    private bool _isConfirming;
    private string? _errorMessage;

    public DailyLogViewModel(IDailyLogServiceClient service, string projectId = "prj_core", string? date = null)
    {
        _service = service ?? throw new ArgumentNullException(nameof(service));
        _selectedProjectId = projectId;
        _selectedDate = string.IsNullOrWhiteSpace(date) ? TodayDateString() : date;
    }

    public static string TodayDateString() => DateTimeOffset.UtcNow.ToString("yyyy-MM-dd", CultureInfo.InvariantCulture);

    public ObservableCollection<DailyLogEntryItem> Entries { get; } = new();
    public string SelectedProjectId { get => _selectedProjectId; set => SetProperty(ref _selectedProjectId, value); }
    public string SelectedDate { get => _selectedDate; set => SetProperty(ref _selectedDate, value); }
    public string SelectedKindFilter { get => _selectedKindFilter; set { if (SetProperty(ref _selectedKindFilter, value)) OnPropertyChanged(nameof(FilteredEntries)); } }
    public string DailySummary { get => _dailySummary; private set => SetProperty(ref _dailySummary, value); }
    public DailyUpdateDraftItem? DailyUpdateDraft { get => _dailyUpdateDraft; private set => SetProperty(ref _dailyUpdateDraft, value); }
    public string DailyUpdateEditText { get => _dailyUpdateEditText; set => SetProperty(ref _dailyUpdateEditText, value); }
    public bool IsLoading { get => _isLoading; private set => SetProperty(ref _isLoading, value); }
    public bool IsConfirming { get => _isConfirming; private set => SetProperty(ref _isConfirming, value); }
    public string? ErrorMessage { get => _errorMessage; private set => SetProperty(ref _errorMessage, value); }

    public IReadOnlyList<DailyLogEntryItem> FilteredEntries
        => string.IsNullOrWhiteSpace(SelectedKindFilter)
            ? Entries.ToArray()
            : Entries.Where(e => string.Equals(e.Kind, SelectedKindFilter, StringComparison.OrdinalIgnoreCase)).ToArray();

    public async Task LoadAsync(CancellationToken ct = default)
    {
        IsLoading = true;
        ErrorMessage = null;
        try
        {
            var (entries, summary) = await _service.GetDailyLogAsync(SelectedProjectId, SelectedDate, ct).ConfigureAwait(false);
            Entries.Clear();
            foreach (var e in entries.OrderByDescending(static x => x.AtMs)) Entries.Add(e);
            DailySummary = summary;
            OnPropertyChanged(nameof(FilteredEntries));

            DailyUpdateDraft = await _service.GetDailyUpdateAsync(SelectedDate, SelectedProjectId, ct).ConfigureAwait(false);
            DailyUpdateEditText = DailyUpdateDraft?.BodyMarkdown ?? string.Empty;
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

    public async Task<DailyUpdateDraftItem?> ConfirmAndPostDailyUpdateAsync(CancellationToken ct = default)
    {
        if (DailyUpdateDraft is null) return null;
        IsConfirming = true;
        ErrorMessage = null;
        try
        {
            var body = string.IsNullOrWhiteSpace(DailyUpdateEditText) ? DailyUpdateDraft.BodyMarkdown : DailyUpdateEditText.Trim();
            DailyUpdateDraft = await _service.ConfirmDailyUpdateAsync(DailyUpdateDraft.ReportId, body, ct).ConfigureAwait(false);
            DailyUpdateEditText = DailyUpdateDraft.BodyMarkdown;
            var (refreshed, _) = await _service.GetDailyLogAsync(SelectedProjectId, SelectedDate, ct).ConfigureAwait(false);
            Entries.Clear();
            foreach (var e in refreshed.OrderByDescending(static x => x.AtMs)) Entries.Add(e);
            OnPropertyChanged(nameof(FilteredEntries));
            return DailyUpdateDraft;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return null;
        }
        finally
        {
            IsConfirming = false;
        }
    }

    public async Task ShiftDayAsync(int offsetDays, CancellationToken ct = default)
    {
        if (DateOnly.TryParseExact(SelectedDate, "yyyy-MM-dd", CultureInfo.InvariantCulture, DateTimeStyles.None, out var current))
        {
            SelectedDate = current.AddDays(offsetDays).ToString("yyyy-MM-dd", CultureInfo.InvariantCulture);
            await LoadAsync(ct).ConfigureAwait(false);
        }
    }
}
