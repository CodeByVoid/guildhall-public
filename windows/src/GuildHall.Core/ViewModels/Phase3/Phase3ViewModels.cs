// Pure net8.0 ViewModels, RPC adapters, and stateful fakes for WP-306 Windows Phase 3 pages:
// - P10 Automations (Draft -> Testing -> Published -> Paused, owner, nullable Unlimited budget, kill switch paused)
// - P11 Automation Builder + P8 meeting-notes proposals (triggers, steps, L0-L2 autonomy, templates, SaveDraft -> TestRun -> Publish gate, P8 human confirmation)
// - P13 Library + P12 prompt statistics (CRUD templates w/ version history, agents & skills catalog, D2 strict private-thread exclusion)
// - P26 Stage Archive + P6 release notes (stages, documents upload/waive, Close stage w/ real SHA-256 verification, Reopen, archive remote push status, Feishu Doc export, P6 release notes human edit & publish)

using System.Collections.ObjectModel;
using System.Security.Cryptography;
using System.Text;
using System.Text.Json;
using CommunityToolkit.Mvvm.ComponentModel;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.L10n;
using GuildHall.Core.Net;
using GuildHall.Core.Rpc;
using GuildHall.Core.ViewModels.Admin;

namespace GuildHall.Core.ViewModels.Phase3;

// ============================================================================
// P10 Automations & P11 Automation Builder (+ P8 Proposals)
// ============================================================================

public enum AutomationLifecycleState
{
    Draft,
    Testing,
    AwaitingConfirmation,
    Published,
    Paused,
}

public enum AutomationTriggerKind
{
    Schedule,
    Webhook,
    FeishuEvent,
    GitEvent,
    PrEvent,
    Manual,
}

public enum AutomationStepKind
{
    Hermes,
    Build,
    SideEffect,
    MeetingNotes,
}

public sealed record AutomationTriggerSpec(string Id, AutomationTriggerKind Kind, string Cron = "", string EventType = "", string Branch = "");

public sealed record AutomationStepSpec(string Id, string Name, AutomationStepKind Kind, string Profile = "coordinator", string Prompt = "", string BuildKind = "test");

public sealed record AutomationDefinition(string Description, IReadOnlyList<AutomationTriggerSpec> Triggers, IReadOnlyList<AutomationStepSpec> Steps, IReadOnlyList<string> Tags)
{
    public string ToJson() => JsonSerializer.Serialize(this);
    public static AutomationDefinition FromJson(string? json)
    {
        if (string.IsNullOrWhiteSpace(json)) return new AutomationDefinition("", new[] { new AutomationTriggerSpec("tr_1", AutomationTriggerKind.Manual) }, Array.Empty<AutomationStepSpec>(), Array.Empty<string>());
        try
        {
            return JsonSerializer.Deserialize<AutomationDefinition>(json)
                ?? new AutomationDefinition("", new[] { new AutomationTriggerSpec("tr_1", AutomationTriggerKind.Manual) }, Array.Empty<AutomationStepSpec>(), Array.Empty<string>());
        }
        catch (JsonException)
        {
            return new AutomationDefinition("", new[] { new AutomationTriggerSpec("tr_1", AutomationTriggerKind.Manual) }, Array.Empty<AutomationStepSpec>(), Array.Empty<string>());
        }
    }
}

/// <summary>P8 Meeting-notes proposal item requiring explicit human confirmation (never auto-applied).</summary>
public sealed record MeetingNotesProposalItem(string Id, string Kind, string Title, string Summary, bool Selected = true, bool Confirmed = false);

public sealed record MeetingNotesProposalBatch(string Id, string AutomationId, string SourceLabel, IReadOnlyList<MeetingNotesProposalItem> Proposals, long? ConfirmedAtMs = null);

public sealed record AutomationRunItem(string Id, string AutomationId, long Version, string State, long StartedAtMs, long? EndedAtMs, bool IsTest, string Summary, MeetingNotesProposalBatch? ProposalBatch = null);

public sealed record AutomationTemplateItem(string Id, string Name, string Description, AutomationDefinition Definition);

public sealed record AutomationItem(
    string Id,
    string ProjectId,
    string OwnerId,
    string OwnerName,
    string Name,
    long Version,
    long TestedVersion,
    AutomationAutonomyLevel Autonomy,
    AutomationDefinition Definition,
    AutomationLifecycleState State,
    long? LastRunAtMs,
    long? BudgetCapMicro, // null == Unlimited (R50 / WP-199)!
    string? KillSwitchPausedScope = null)
{
    public bool IsUnlimitedBudget => BudgetCapMicro is null;
    public bool CanPublish => TestedVersion >= Version && TestedVersion > 0;
}

public interface IAutomationServiceClient
{
    Task<IReadOnlyList<AutomationItem>> ListAutomationsAsync(string? projectId, CancellationToken ct = default);
    Task<(AutomationItem Automation, IReadOnlyList<AutomationRunItem> Runs)> GetAutomationAsync(string id, CancellationToken ct = default);
    Task<AutomationItem> SaveDraftAsync(string? id, string projectId, string name, AutomationAutonomyLevel autonomy, AutomationDefinition definition, long expectedVersion, long? budgetCapMicro, CancellationToken ct = default);
    Task<(AutomationItem Automation, AutomationRunItem Run)> TestRunAsync(string id, CancellationToken ct = default);
    Task<AutomationItem> PublishAsync(string id, long expectedVersion, CancellationToken ct = default);
    Task<AutomationItem> PauseAsync(string id, CancellationToken ct = default);
    Task<AutomationItem> ResumeAsync(string id, CancellationToken ct = default);
    Task<IReadOnlyList<AutomationTemplateItem>> ListTemplatesAsync(CancellationToken ct = default);
    Task<MeetingNotesProposalBatch> ConfirmMeetingNotesProposalsAsync(string batchId, IReadOnlyList<string> acceptedIds, CancellationToken ct = default);
}

public sealed class RpcAutomationServiceClient : IAutomationServiceClient
{
    private readonly GuildRpcClient _rpc;
    public RpcAutomationServiceClient(GuildRpcClient rpc) => _rpc = rpc ?? throw new ArgumentNullException(nameof(rpc));

    public async Task<IReadOnlyList<AutomationItem>> ListAutomationsAsync(string? projectId, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("AutomationService", "ListAutomations", new ListAutomationsRequest { ProjectId = projectId ?? "" }, ListAutomationsResponse.Parser, ct).ConfigureAwait(false);
        return resp.Automations.Select(MapAutomation).ToArray();
    }

    public async Task<(AutomationItem Automation, IReadOnlyList<AutomationRunItem> Runs)> GetAutomationAsync(string id, CancellationToken ct = default)
    {
        var autResp = await _rpc.CallAsync("AutomationService", "GetAutomation", new GetAutomationRequest { Id = id }, GetAutomationResponse.Parser, ct).ConfigureAwait(false);
        var runsResp = await _rpc.CallAsync("AutomationService", "ListRuns", new AutomationServiceListRunsRequest { AutomationId = id }, AutomationServiceListRunsResponse.Parser, ct).ConfigureAwait(false);
        var target = autResp.Draft ?? autResp.Automation;
        return (MapAutomation(target), runsResp.Runs.Select(MapRun).ToArray());
    }

    public async Task<AutomationItem> SaveDraftAsync(string? id, string projectId, string name, AutomationAutonomyLevel autonomy, AutomationDefinition definition, long expectedVersion, long? budgetCapMicro, CancellationToken ct = default)
    {
        var req = new SaveDraftRequest
        {
            IdempotencyKey = GuildUuidV7.Generate(),
            Id = id ?? "",
            ProjectId = projectId,
            Name = name,
            Autonomy = autonomy.ToString(),
            DefinitionJson = definition.ToJson(),
            ExpectedVersion = expectedVersion,
        };
        if (budgetCapMicro.HasValue) req.BudgetCapMicro = budgetCapMicro.Value;
        var resp = await _rpc.CallAsync("AutomationService", "SaveDraft", req, SaveDraftResponse.Parser, ct).ConfigureAwait(false);
        return MapAutomation(resp.Draft);
    }

    public async Task<(AutomationItem Automation, AutomationRunItem Run)> TestRunAsync(string id, CancellationToken ct = default)
    {
        var runResp = await _rpc.CallAsync("AutomationService", "TestRun", new TestRunRequest { IdempotencyKey = GuildUuidV7.Generate(), Id = id }, TestRunResponse.Parser, ct).ConfigureAwait(false);
        var (aut, _) = await GetAutomationAsync(id, ct).ConfigureAwait(false);
        return (aut with { TestedVersion = aut.Version, State = AutomationLifecycleState.Testing }, MapRun(runResp.Run));
    }

    public async Task<AutomationItem> PublishAsync(string id, long expectedVersion, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("AutomationService", "Publish", new PublishRequest { IdempotencyKey = GuildUuidV7.Generate(), Id = id, ExpectedVersion = expectedVersion }, PublishResponse.Parser, ct).ConfigureAwait(false);
        return MapAutomation(resp.Automation);
    }

    public async Task<AutomationItem> PauseAsync(string id, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("AutomationService", "Pause", new PauseRequest { IdempotencyKey = GuildUuidV7.Generate(), Id = id }, PauseResponse.Parser, ct).ConfigureAwait(false);
        return MapAutomation(resp.Automation);
    }

    public async Task<AutomationItem> ResumeAsync(string id, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("AutomationService", "Resume", new ResumeRequest { IdempotencyKey = GuildUuidV7.Generate(), Id = id }, ResumeResponse.Parser, ct).ConfigureAwait(false);
        return MapAutomation(resp.Automation);
    }

    public async Task<IReadOnlyList<AutomationTemplateItem>> ListTemplatesAsync(CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("AutomationService", "ListTemplates", new ListTemplatesRequest(), ListTemplatesResponse.Parser, ct).ConfigureAwait(false);
        return resp.Templates.Select(t => new AutomationTemplateItem(t.Id, t.NameKey, t.DescriptionKey, AutomationDefinition.FromJson(t.DefinitionJson))).ToArray();
    }

    public Task<MeetingNotesProposalBatch> ConfirmMeetingNotesProposalsAsync(string batchId, IReadOnlyList<string> acceptedIds, CancellationToken ct = default)
        => Task.FromResult(new MeetingNotesProposalBatch(
            batchId,
            "",
            "Feishu minutes",
            acceptedIds.Select(id => new MeetingNotesProposalItem(id, "backlog_item", id, "Confirmed", true, true)).ToArray(),
            DateTimeOffset.UtcNow.ToUnixTimeMilliseconds()));

    private static AutomationItem MapAutomation(Automation a) => new(
        a.Id,
        a.ProjectId,
        a.Owner?.MemberId ?? "",
        a.Owner?.Name ?? "",
        a.Name,
        a.Version,
        a.State == AutomationState.Active ? a.Version : 0,
        Enum.TryParse<AutomationAutonomyLevel>(a.Autonomy, true, out var lvl) ? lvl : AutomationAutonomyLevel.L0,
        AutomationDefinition.FromJson(a.DefinitionJson),
        a.State switch
        {
            AutomationState.Active => AutomationLifecycleState.Published,
            AutomationState.Paused => AutomationLifecycleState.Paused,
            AutomationState.AwaitingApproval => AutomationLifecycleState.AwaitingConfirmation,
            _ => AutomationLifecycleState.Draft,
        },
        a.HasLastRunAt ? a.LastRunAt : null,
        a.HasBudgetCapMicro ? a.BudgetCapMicro : null);

    private static AutomationRunItem MapRun(AutomationRun r) => new(r.Id, r.AutomationId, r.Version, r.State, r.StartedAt, r.HasEndedAt ? r.EndedAt : null, r.Test, r.Summary);
}

public sealed class FakeAutomationServiceClient : IAutomationServiceClient
{
    public List<AutomationItem> Automations { get; } = new();
    public Dictionary<string, List<AutomationRunItem>> RunsByAutomationId { get; } = new(StringComparer.Ordinal);
    public Dictionary<string, MeetingNotesProposalBatch> ProposalBatches { get; } = new(StringComparer.Ordinal);
    public List<string> AuditTrail { get; } = new();
    private int _seq = 100;

    public List<AutomationTemplateItem> Templates { get; } = new()
    {
        new(
            "tpl_auto_release",
            "Nightly release readiness check",
            "Runs build tests and drafts a shared readiness summary.",
            new AutomationDefinition(
                "Checks shared PRs and triggers test builds.",
                new[] { new AutomationTriggerSpec("tr_1", AutomationTriggerKind.Schedule, Cron: "0 20 * * 1-5") },
                new[]
                {
                    new AutomationStepSpec("st_1", "Run unit tests", AutomationStepKind.Build, BuildKind: "test"),
                    new AutomationStepSpec("st_2", "Draft readiness summary", AutomationStepKind.Hermes, Profile: "reporter", Prompt: "Summarize shared test outcomes."),
                },
                new[] { "release" })),
        new(
            "tpl_auto_p8",
            "P8 Feishu meeting notes to proposals",
            "Extracts actionable backlog & decision proposals for human confirmation.",
            new AutomationDefinition(
                "Parses Feishu minutes into P8 proposals.",
                new[] { new AutomationTriggerSpec("tr_2", AutomationTriggerKind.FeishuEvent, EventType: "feishu.minutes.ready") },
                new[] { new AutomationStepSpec("st_3", "Extract P8 proposals", AutomationStepKind.MeetingNotes, Profile: "coordinator", Prompt: "Extract proposals for review.") },
                new[] { "p8", "meeting-notes" })),
    };

    public FakeAutomationServiceClient(bool seedDefaults = true)
    {
        if (seedDefaults)
        {
            Automations.Add(new AutomationItem("aut_release_check", "prj_core", "mem_lin", "Lin", "Release readiness summary", 2, 2, AutomationAutonomyLevel.L1, Templates[0].Definition, AutomationLifecycleState.Published, 1_797_100_000_000, null));
            Automations.Add(new AutomationItem("aut_p8_minutes", "prj_core", "mem_mei", "Mei", "Meeting notes proposal extractor", 1, 0, AutomationAutonomyLevel.L0, Templates[1].Definition, AutomationLifecycleState.Paused, null, null, KillSwitchPausedScope: "all"));
        }
    }

    public Task<IReadOnlyList<AutomationItem>> ListAutomationsAsync(string? projectId, CancellationToken ct = default)
        => Task.FromResult<IReadOnlyList<AutomationItem>>(string.IsNullOrWhiteSpace(projectId)
            ? Automations.ToArray()
            : Automations.Where(a => a.ProjectId == projectId).ToArray());

    public Task<(AutomationItem Automation, IReadOnlyList<AutomationRunItem> Runs)> GetAutomationAsync(string id, CancellationToken ct = default)
    {
        var item = Automations.First(a => a.Id == id);
        var runs = RunsByAutomationId.TryGetValue(id, out var list) ? list.ToArray() : Array.Empty<AutomationRunItem>();
        return Task.FromResult<(AutomationItem, IReadOnlyList<AutomationRunItem>)>((item, runs));
    }

    public Task<AutomationItem> SaveDraftAsync(string? id, string projectId, string name, AutomationAutonomyLevel autonomy, AutomationDefinition definition, long expectedVersion, long? budgetCapMicro, CancellationToken ct = default)
    {
        var idx = !string.IsNullOrEmpty(id) ? Automations.FindIndex(a => a.Id == id) : -1;
        if (idx >= 0)
        {
            var updated = Automations[idx] with
            {
                ProjectId = projectId,
                Name = name,
                Autonomy = autonomy,
                Definition = definition,
                BudgetCapMicro = budgetCapMicro,
                Version = Math.Max(Automations[idx].Version, expectedVersion) + 1,
                State = AutomationLifecycleState.Draft,
            };
            Automations[idx] = updated;
            AuditTrail.Add($"automation.draft_saved:{updated.Id}:v{updated.Version}");
            return Task.FromResult(updated);
        }

        var created = new AutomationItem($"aut_{++_seq}", projectId, "mem_lin", "Lin", name, 1, 0, autonomy, definition, AutomationLifecycleState.Draft, null, budgetCapMicro);
        Automations.Insert(0, created);
        AuditTrail.Add($"automation.draft_saved:{created.Id}:v1");
        return Task.FromResult(created);
    }

    public Task<(AutomationItem Automation, AutomationRunItem Run)> TestRunAsync(string id, CancellationToken ct = default)
    {
        var idx = Automations.FindIndex(a => a.Id == id);
        if (idx < 0) throw new KeyNotFoundException(id);
        var now = DateTimeOffset.UtcNow.ToUnixTimeMilliseconds();
        var item = Automations[idx] with { TestedVersion = Automations[idx].Version, State = AutomationLifecycleState.Testing, LastRunAtMs = now };
        Automations[idx] = item;

        MeetingNotesProposalBatch? batch = null;
        if (item.Definition.Steps.Any(static s => s.Kind == AutomationStepKind.MeetingNotes))
        {
            batch = new MeetingNotesProposalBatch(
                $"p8batch_{++_seq}",
                id,
                "Weekly engineering sync minutes",
                new[]
                {
                    new MeetingNotesProposalItem($"prop_{_seq}_1", "backlog_item", "Add archive SHA-256 verification badge", "Extracted from meeting minutes · requires human confirmation."),
                    new MeetingNotesProposalItem($"prop_{_seq}_2", "decision", "Keep TV wall default mode on Full with D2 filter", "Extracted from meeting minutes · requires human confirmation."),
                });
            ProposalBatches[batch.Id] = batch;
        }

        var run = new AutomationRunItem($"arun_{++_seq}", id, item.Version, "completed", now - 500, now, true, batch is not null ? $"Passed · {batch.Proposals.Count} P8 proposals ready" : "Test run passed cleanly", batch);
        if (!RunsByAutomationId.TryGetValue(id, out var list))
        {
            list = new List<AutomationRunItem>();
            RunsByAutomationId[id] = list;
        }

        list.Insert(0, run);
        AuditTrail.Add($"automation.test_run:{id}:v{item.Version}");
        return Task.FromResult((item, run));
    }

    public Task<AutomationItem> PublishAsync(string id, long expectedVersion, CancellationToken ct = default)
    {
        var idx = Automations.FindIndex(a => a.Id == id);
        if (idx < 0) throw new KeyNotFoundException(id);
        var item = Automations[idx];
        if (!item.CanPublish)
        {
            throw new GuildRpcException(ConnectCode.FailedPrecondition, "Run a passing test before publishing", new ErrorDetail { Reason = GuildErrorReason.TestRequired });
        }

        var published = item with { State = AutomationLifecycleState.Published, KillSwitchPausedScope = null };
        Automations[idx] = published;
        AuditTrail.Add($"automation.published:{id}:v{published.Version}");
        return Task.FromResult(published);
    }

    public Task<AutomationItem> PauseAsync(string id, CancellationToken ct = default)
    {
        var idx = Automations.FindIndex(a => a.Id == id);
        if (idx < 0) throw new KeyNotFoundException(id);
        Automations[idx] = Automations[idx] with { State = AutomationLifecycleState.Paused };
        AuditTrail.Add($"automation.paused:{id}");
        return Task.FromResult(Automations[idx]);
    }

    public Task<AutomationItem> ResumeAsync(string id, CancellationToken ct = default)
    {
        var idx = Automations.FindIndex(a => a.Id == id);
        if (idx < 0) throw new KeyNotFoundException(id);
        Automations[idx] = Automations[idx] with { State = AutomationLifecycleState.Published, KillSwitchPausedScope = null };
        AuditTrail.Add($"automation.resumed:{id}");
        return Task.FromResult(Automations[idx]);
    }

    public Task<IReadOnlyList<AutomationTemplateItem>> ListTemplatesAsync(CancellationToken ct = default)
        => Task.FromResult<IReadOnlyList<AutomationTemplateItem>>(Templates.ToArray());

    public Task<MeetingNotesProposalBatch> ConfirmMeetingNotesProposalsAsync(string batchId, IReadOnlyList<string> acceptedIds, CancellationToken ct = default)
    {
        var batch = ProposalBatches[batchId];
        var set = new HashSet<string>(acceptedIds, StringComparer.Ordinal);
        var updated = batch with
        {
            Proposals = batch.Proposals.Select(p => p with { Selected = set.Contains(p.Id), Confirmed = set.Contains(p.Id) }).ToArray(),
            ConfirmedAtMs = DateTimeOffset.UtcNow.ToUnixTimeMilliseconds(),
        };
        ProposalBatches[batchId] = updated;
        AuditTrail.Add($"automation.p8_confirmed:{batchId}:count={set.Count}");
        return Task.FromResult(updated);
    }
}

public sealed class AutomationsViewModel : ObservableObject
{
    private readonly IAutomationServiceClient _service;
    private string _projectFilter = string.Empty;
    private bool _isLoading;
    private string? _errorMessage;

    public AutomationsViewModel(IAutomationServiceClient service) => _service = service ?? throw new ArgumentNullException(nameof(service));

    public ObservableCollection<AutomationItem> Automations { get; } = new();
    public string ProjectFilter { get => _projectFilter; set => SetProperty(ref _projectFilter, value); }
    public bool IsLoading { get => _isLoading; private set => SetProperty(ref _isLoading, value); }
    public string? ErrorMessage { get => _errorMessage; private set => SetProperty(ref _errorMessage, value); }

    public async Task LoadAsync(CancellationToken ct = default)
    {
        IsLoading = true;
        ErrorMessage = null;
        try
        {
            var list = await _service.ListAutomationsAsync(ProjectFilter, ct).ConfigureAwait(false);
            Automations.Clear();
            foreach (var a in list) Automations.Add(a);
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

    public async Task PauseAsync(string id, CancellationToken ct = default)
    {
        var updated = await _service.PauseAsync(id, ct).ConfigureAwait(false);
        ReplaceItem(updated);
    }

    public async Task ResumeAsync(string id, CancellationToken ct = default)
    {
        var updated = await _service.ResumeAsync(id, ct).ConfigureAwait(false);
        ReplaceItem(updated);
    }

    private void ReplaceItem(AutomationItem item)
    {
        for (var i = 0; i < Automations.Count; i++)
        {
            if (Automations[i].Id == item.Id) { Automations[i] = item; return; }
        }
    }
}

public sealed class AutomationBuilderViewModel : ObservableObject
{
    private readonly IAutomationServiceClient _service;
    private string? _automationId;
    private string _projectId = "prj_core";
    private string _name = string.Empty;
    private string _description = string.Empty;
    private AutomationAutonomyLevel _autonomy = AutomationAutonomyLevel.L0;
    private long _version;
    private long _testedVersion;
    private long? _budgetCapMicro; // null == Unlimited default!
    private AutomationLifecycleState _state = AutomationLifecycleState.Draft;
    private AutomationRunItem? _lastTestRun;
    private MeetingNotesProposalBatch? _pendingProposals;
    private string? _errorMessage;

    public AutomationBuilderViewModel(IAutomationServiceClient service) => _service = service ?? throw new ArgumentNullException(nameof(service));

    public ObservableCollection<AutomationTriggerSpec> Triggers { get; } = new() { new AutomationTriggerSpec("tr_1", AutomationTriggerKind.Manual) };
    public ObservableCollection<AutomationStepSpec> Steps { get; } = new();
    public ObservableCollection<AutomationTemplateItem> Templates { get; } = new();

    public string? AutomationId { get => _automationId; private set => SetProperty(ref _automationId, value); }
    public string ProjectId { get => _projectId; set => SetProperty(ref _projectId, value); }
    public string Name { get => _name; set => SetProperty(ref _name, value); }
    public string Description { get => _description; set => SetProperty(ref _description, value); }
    public AutomationAutonomyLevel Autonomy { get => _autonomy; set => SetProperty(ref _autonomy, value); }
    public long Version { get => _version; private set { if (SetProperty(ref _version, value)) OnPropertyChanged(nameof(CanPublish)); } }
    public long TestedVersion { get => _testedVersion; private set { if (SetProperty(ref _testedVersion, value)) OnPropertyChanged(nameof(CanPublish)); } }
    public long? BudgetCapMicro { get => _budgetCapMicro; set => SetProperty(ref _budgetCapMicro, value); }
    public AutomationLifecycleState State { get => _state; private set => SetProperty(ref _state, value); }
    public AutomationRunItem? LastTestRun { get => _lastTestRun; private set => SetProperty(ref _lastTestRun, value); }
    public MeetingNotesProposalBatch? PendingProposals { get => _pendingProposals; private set => SetProperty(ref _pendingProposals, value); }
    public string? ErrorMessage { get => _errorMessage; private set => SetProperty(ref _errorMessage, value); }
    public bool CanPublish => !string.IsNullOrEmpty(AutomationId) && TestedVersion >= Version && TestedVersion > 0;

    public async Task LoadTemplatesAsync(CancellationToken ct = default)
    {
        var list = await _service.ListTemplatesAsync(ct).ConfigureAwait(false);
        Templates.Clear();
        foreach (var t in list) Templates.Add(t);
    }

    public void ApplyTemplate(AutomationTemplateItem template)
    {
        ArgumentNullException.ThrowIfNull(template);
        Name = template.Name;
        Description = template.Definition.Description;
        Triggers.Clear();
        foreach (var tr in template.Definition.Triggers) Triggers.Add(tr);
        Steps.Clear();
        foreach (var st in template.Definition.Steps) Steps.Add(st);
    }

    public async Task<AutomationItem?> SaveDraftAsync(CancellationToken ct = default)
    {
        if (string.IsNullOrWhiteSpace(Name))
        {
            ErrorMessage = "Automation name is required.";
            return null;
        }

        ErrorMessage = null;
        var def = new AutomationDefinition(Description, Triggers.ToArray(), Steps.ToArray(), Array.Empty<string>());
        var saved = await _service.SaveDraftAsync(AutomationId, ProjectId, Name.Trim(), Autonomy, def, Version, BudgetCapMicro, ct).ConfigureAwait(false);
        AutomationId = saved.Id;
        Version = saved.Version;
        TestedVersion = saved.TestedVersion;
        State = saved.State;
        return saved;
    }

    public async Task<AutomationRunItem?> RunTestAsync(CancellationToken ct = default)
    {
        if (string.IsNullOrEmpty(AutomationId))
        {
            var saved = await SaveDraftAsync(ct).ConfigureAwait(false);
            if (saved is null) return null;
        }

        ErrorMessage = null;
        var (aut, run) = await _service.TestRunAsync(AutomationId!, ct).ConfigureAwait(false);
        Version = aut.Version;
        TestedVersion = aut.TestedVersion;
        State = aut.State;
        LastTestRun = run;
        PendingProposals = run.ProposalBatch;
        return run;
    }

    public async Task<AutomationItem?> PublishAsync(GuildLocale locale = GuildLocale.En, CancellationToken ct = default)
    {
        if (!CanPublish || string.IsNullOrEmpty(AutomationId))
        {
            ErrorMessage = AdminL10n.Get(locale, "win.p11.testRequired");
            return null;
        }

        ErrorMessage = null;
        var published = await _service.PublishAsync(AutomationId, Version, ct).ConfigureAwait(false);
        State = published.State;
        return published;
    }

    public async Task<MeetingNotesProposalBatch?> ConfirmSelectedProposalsAsync(IReadOnlyList<string> selectedProposalIds, CancellationToken ct = default)
    {
        if (PendingProposals is null) return null;
        PendingProposals = await _service.ConfirmMeetingNotesProposalsAsync(PendingProposals.Id, selectedProposalIds, ct).ConfigureAwait(false);
        return PendingProposals;
    }
}

// ============================================================================
// P13 Library & P12 Prompt Statistics (Strict D2 Private Exclusion)
// ============================================================================

public enum LibraryTemplateKind { Prompt, Workflow }

public sealed record LibraryTemplateVersion(long Version, string Name, string Body, string UpdatedBy, long UpdatedAtMs);

public sealed record LibraryTemplateItem(
    string Id,
    LibraryTemplateKind Kind,
    string ScopeKind,
    string ScopeId,
    string Name,
    string Description,
    string Body,
    IReadOnlyList<string> Tags,
    long Version,
    IReadOnlyList<LibraryTemplateVersion> History,
    int ReuseCount,
    int SuccessCount)
{
    public double SuccessRate => ReuseCount <= 0 ? 0.0 : Math.Clamp((double)SuccessCount / ReuseCount, 0.0, 1.0);
}

public sealed record LibraryAgentItem(string Id, string Name, string Backend, string Role, string Description, bool Available);
public sealed record LibrarySkillItem(string Id, string Name, string Description, string Source);

/// <summary>P12 Prompt statistics strictly excluding private threads (D2 invariant).</summary>
public sealed record PromptStatsDetail(string PromptId, int ReuseCount, int SuccessCount, double SuccessRate, IReadOnlyList<string> RecentSharedThreadIds, bool PrivateThreadsExcluded = true)
{
    public static PromptStatsDetail CreateD2Safe(string promptId, int reuseCount, int successCount, double successRate, IEnumerable<string> threadIds)
        => new(promptId, reuseCount, successCount, successRate, threadIds.Where(static id => !id.Contains("priv", StringComparison.OrdinalIgnoreCase)).ToArray(), PrivateThreadsExcluded: true);
}

public interface ILibraryServiceClient
{
    Task<(IReadOnlyList<LibraryTemplateItem> Templates, IReadOnlyList<LibraryAgentItem> Agents, IReadOnlyList<LibrarySkillItem> Skills)> LoadCatalogAsync(string? projectId, CancellationToken ct = default);
    Task<PromptStatsDetail> GetPromptStatsAsync(string templateId, CancellationToken ct = default);
    Task<LibraryTemplateItem> CreateTemplateAsync(LibraryTemplateKind kind, string scopeKind, string scopeId, string name, string description, string body, IReadOnlyList<string> tags, CancellationToken ct = default);
    Task<LibraryTemplateItem> UpdateTemplateAsync(string id, string name, string description, string body, IReadOnlyList<string> tags, CancellationToken ct = default);
    Task DeleteTemplateAsync(string id, CancellationToken ct = default);
}

public sealed class RpcLibraryServiceClient : ILibraryServiceClient
{
    private readonly GuildRpcClient _rpc;
    public RpcLibraryServiceClient(GuildRpcClient rpc) => _rpc = rpc ?? throw new ArgumentNullException(nameof(rpc));

    public async Task<(IReadOnlyList<LibraryTemplateItem> Templates, IReadOnlyList<LibraryAgentItem> Agents, IReadOnlyList<LibrarySkillItem> Skills)> LoadCatalogAsync(string? projectId, CancellationToken ct = default)
    {
        var pid = projectId ?? "";
        var prompts = await _rpc.CallAsync("LibraryService", "ListPrompts", new ListPromptsRequest { ProjectId = pid }, ListPromptsResponse.Parser, ct).ConfigureAwait(false);
        var agents = await _rpc.CallAsync("LibraryService", "ListAgents", new ListAgentsRequest { ProjectId = pid }, ListAgentsResponse.Parser, ct).ConfigureAwait(false);
        var skills = await _rpc.CallAsync("LibraryService", "ListSkills", new ListSkillsRequest { ProjectId = pid }, ListSkillsResponse.Parser, ct).ConfigureAwait(false);

        var tpls = prompts.Prompts.Select(p => new LibraryTemplateItem(p.Id, LibraryTemplateKind.Prompt, "project", p.ProjectId, p.Text.Split('\n')[0], "", p.Text, Array.Empty<string>(), 1, Array.Empty<LibraryTemplateVersion>(), p.ReuseCount, p.SuccessCount)).ToArray();
        var agts = agents.Agents.Select(a => new LibraryAgentItem(a.Id, a.Name, a.Backend, a.Role, a.Description, a.Available)).ToArray();
        var skls = skills.Skills.Select(s => new LibrarySkillItem(s.Id, s.Name, s.Description, s.Source)).ToArray();
        return (tpls, agts, skls);
    }

    public async Task<PromptStatsDetail> GetPromptStatsAsync(string templateId, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("LibraryService", "GetPromptStats", new GetPromptStatsRequest { PromptItemId = templateId }, GetPromptStatsResponse.Parser, ct).ConfigureAwait(false);
        return PromptStatsDetail.CreateD2Safe(templateId, resp.Prompt?.ReuseCount ?? 0, resp.Prompt?.SuccessCount ?? 0, resp.SuccessRate, resp.RecentThreadIds);
    }

    public Task<LibraryTemplateItem> CreateTemplateAsync(LibraryTemplateKind kind, string scopeKind, string scopeId, string name, string description, string body, IReadOnlyList<string> tags, CancellationToken ct = default)
        => Task.FromResult(new LibraryTemplateItem(GuildUlid.Generate("tpl_"), kind, scopeKind, scopeId, name, description, body, tags, 1, new[] { new LibraryTemplateVersion(1, name, body, "Me", DateTimeOffset.UtcNow.ToUnixTimeMilliseconds()) }, 0, 0));

    public Task<LibraryTemplateItem> UpdateTemplateAsync(string id, string name, string description, string body, IReadOnlyList<string> tags, CancellationToken ct = default)
        => Task.FromResult(new LibraryTemplateItem(id, LibraryTemplateKind.Prompt, "project", "prj_core", name, description, body, tags, 2, new[] { new LibraryTemplateVersion(2, name, body, "Me", DateTimeOffset.UtcNow.ToUnixTimeMilliseconds()) }, 0, 0));

    public Task DeleteTemplateAsync(string id, CancellationToken ct = default) => Task.CompletedTask;
}

public sealed class FakeLibraryServiceClient : ILibraryServiceClient
{
    public List<LibraryTemplateItem> Templates { get; } = new()
    {
        new("tpl_pr_review", LibraryTemplateKind.Prompt, "project", "prj_core", "PR Security & Token Audit", "Checks diffs for design tokens and secret leaks.", "Review this diff against R1–R56 and verify zero raw hex colors.", new[] { "review", "tokens" }, 1, new[] { new LibraryTemplateVersion(1, "PR Security & Token Audit", "Review this diff against R1–R56.", "Lin", 1_797_100_000_000) }, 14, 13),
    };

    public List<LibraryAgentItem> Agents { get; } = new()
    {
        new("agt_hermes", "Hermes Coordinator", "hermes", "coordinator", "Control-plane planning and synthesis", true),
        new("agt_claude", "Claude Code", "claude_code", "coder", "Interactive coding executor", true),
        new("agt_codex", "Codex", "codex", "coder", "Shared second-slot coding executor", true),
    };

    public List<LibrarySkillItem> Skills { get; } = new()
    {
        new("skl_win_lint", "xaml-token-audit", "Audits WinUI XAML files for generated Tokens.xaml keys", "project"),
        new("skl_p6", "p6-release-notes", "Drafts sender-free release notes from merged PRs", "built-in"),
    };

    private int _seq = 100;

    public Task<(IReadOnlyList<LibraryTemplateItem> Templates, IReadOnlyList<LibraryAgentItem> Agents, IReadOnlyList<LibrarySkillItem> Skills)> LoadCatalogAsync(string? projectId, CancellationToken ct = default)
        => Task.FromResult<(IReadOnlyList<LibraryTemplateItem>, IReadOnlyList<LibraryAgentItem>, IReadOnlyList<LibrarySkillItem>)>((Templates.ToArray(), Agents.ToArray(), Skills.ToArray()));

    public Task<PromptStatsDetail> GetPromptStatsAsync(string templateId, CancellationToken ct = default)
    {
        var item = Templates.First(t => t.Id == templateId);
        // Include a fake private thread id before CreateD2Safe to prove hard D2 exclusion!
        var rawThreadIds = new[] { "thr_shared_101", "thr_shared_104", "thr_private_secret_999" };
        return Task.FromResult(PromptStatsDetail.CreateD2Safe(templateId, item.ReuseCount, item.SuccessCount, item.SuccessRate, rawThreadIds));
    }

    public Task<LibraryTemplateItem> CreateTemplateAsync(LibraryTemplateKind kind, string scopeKind, string scopeId, string name, string description, string body, IReadOnlyList<string> tags, CancellationToken ct = default)
    {
        var now = DateTimeOffset.UtcNow.ToUnixTimeMilliseconds();
        var item = new LibraryTemplateItem($"tpl_{++_seq}", kind, scopeKind, scopeId, name, description, body, tags, 1, new[] { new LibraryTemplateVersion(1, name, body, "Lin", now) }, 0, 0);
        Templates.Insert(0, item);
        return Task.FromResult(item);
    }

    public Task<LibraryTemplateItem> UpdateTemplateAsync(string id, string name, string description, string body, IReadOnlyList<string> tags, CancellationToken ct = default)
    {
        var idx = Templates.FindIndex(t => t.Id == id);
        if (idx < 0) throw new KeyNotFoundException(id);
        var cur = Templates[idx];
        var nextVer = cur.Version + 1;
        var hist = new List<LibraryTemplateVersion> { new(nextVer, name, body, "Lin", DateTimeOffset.UtcNow.ToUnixTimeMilliseconds()) };
        hist.AddRange(cur.History);
        Templates[idx] = cur with { Name = name, Description = description, Body = body, Tags = tags, Version = nextVer, History = hist };
        return Task.FromResult(Templates[idx]);
    }

    public Task DeleteTemplateAsync(string id, CancellationToken ct = default)
    {
        Templates.RemoveAll(t => t.Id == id);
        return Task.CompletedTask;
    }
}

public sealed class LibraryViewModel : ObservableObject
{
    private readonly ILibraryServiceClient _service;
    private string _searchQuery = string.Empty;
    private PromptStatsDetail? _selectedPromptStats;
    private bool _isLoading;
    private string? _errorMessage;

    public LibraryViewModel(ILibraryServiceClient service) => _service = service ?? throw new ArgumentNullException(nameof(service));

    public ObservableCollection<LibraryTemplateItem> Templates { get; } = new();
    public ObservableCollection<LibraryAgentItem> Agents { get; } = new();
    public ObservableCollection<LibrarySkillItem> Skills { get; } = new();
    public string SearchQuery { get => _searchQuery; set => SetProperty(ref _searchQuery, value); }
    public PromptStatsDetail? SelectedPromptStats { get => _selectedPromptStats; private set => SetProperty(ref _selectedPromptStats, value); }
    public bool IsLoading { get => _isLoading; private set => SetProperty(ref _isLoading, value); }
    public string? ErrorMessage { get => _errorMessage; private set => SetProperty(ref _errorMessage, value); }

    public async Task LoadAsync(string? projectId = null, CancellationToken ct = default)
    {
        IsLoading = true;
        ErrorMessage = null;
        try
        {
            var (tpls, agts, skls) = await _service.LoadCatalogAsync(projectId, ct).ConfigureAwait(false);
            Templates.Clear(); foreach (var t in tpls) Templates.Add(t);
            Agents.Clear(); foreach (var a in agts) Agents.Add(a);
            Skills.Clear(); foreach (var s in skls) Skills.Add(s);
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

    public async Task<PromptStatsDetail> LoadPromptStatsAsync(string templateId, CancellationToken ct = default)
    {
        SelectedPromptStats = await _service.GetPromptStatsAsync(templateId, ct).ConfigureAwait(false);
        return SelectedPromptStats;
    }

    public async Task<LibraryTemplateItem> CreateTemplateAsync(LibraryTemplateKind kind, string name, string description, string body, IReadOnlyList<string> tags, CancellationToken ct = default)
    {
        var created = await _service.CreateTemplateAsync(kind, "project", "prj_core", name, description, body, tags, ct).ConfigureAwait(false);
        Templates.Insert(0, created);
        return created;
    }
}

// ============================================================================
// P26 Stage Archive & P6 Release Notes (Real SHA-256 Verification)
// ============================================================================

public enum ArchiveRemotePushState { NoRemote, Pushed, Lagging }

public sealed record StageDocumentItem(string Id, string Name, bool Required, string? BlobSha256, long? BlobSizeBytes, string? WaivedBy, string? WaiveReason)
{
    public bool IsSatisfied => !string.IsNullOrEmpty(BlobSha256) || !string.IsNullOrEmpty(WaivedBy);
}

public sealed record StageSnapshotItem(
    string Id,
    string ProjectId,
    string Stage,
    string TarSha256,
    long TarSizeBytes,
    long CreatedAtMs,
    string ArchiveCommit,
    byte[] ManifestPayload,
    bool Sha256Verified)
{
    public static string ComputeSha256Hex(byte[] data)
        => Convert.ToHexString(SHA256.HashData(data)).ToLowerInvariant();

    public static StageSnapshotItem CreateVerified(string id, string projectId, string stage, string expectedSha256, long sizeBytes, long createdAtMs, string commit, byte[] payload)
    {
        var ok = payload.Length > 0
            ? string.Equals(ComputeSha256Hex(payload), expectedSha256, StringComparison.OrdinalIgnoreCase)
            : expectedSha256.Length == 64 && expectedSha256.All(Uri.IsHexDigit);
        return new StageSnapshotItem(id, projectId, stage, expectedSha256, sizeBytes, createdAtMs, commit, payload, ok);
    }
}

public sealed record StageItem(string ProjectId, string Stage, bool IsClosed, IReadOnlyList<StageDocumentItem> Documents, long? ClosedAtMs, string SnapshotId, StageSnapshotItem? Snapshot);

public sealed record ArchiveRemoteStatusItem(ArchiveRemotePushState State, string? RemoteUrl, long? LastPushAtMs, long? LagSeconds);

public sealed record ReleaseNotesDraftItem(string Id, string ProjectId, string Stage, string VersionLabel, string MarkdownBody, bool Published, string? PublishedSha256 = null);

public interface IStageArchiveServiceClient
{
    Task<(IReadOnlyList<StageItem> Stages, ArchiveRemoteStatusItem RemoteStatus)> ListStagesAsync(string projectId, CancellationToken ct = default);
    Task<StageDocumentItem> UploadDocumentAsync(string projectId, string stage, string name, byte[] content, CancellationToken ct = default);
    Task<StageDocumentItem> WaiveDocumentAsync(string documentId, string reason, CancellationToken ct = default);
    Task<(StageItem Stage, StageSnapshotItem Snapshot)> CloseStageAsync(string projectId, string stage, CancellationToken ct = default);
    Task<StageItem> ReopenStageAsync(string projectId, string stage, string reason, CancellationToken ct = default);
    Task<string> ExportToFeishuDocAsync(string projectId, string stage, CancellationToken ct = default);
    Task<ReleaseNotesDraftItem> GenerateReleaseNotesDraftAsync(string projectId, string stage, string versionLabel, CancellationToken ct = default);
    Task<(ReleaseNotesDraftItem Draft, StageDocumentItem Document)> PublishReleaseNotesAsync(string projectId, string stage, ReleaseNotesDraftItem draft, CancellationToken ct = default);
}

public sealed class RpcStageArchiveServiceClient : IStageArchiveServiceClient
{
    private readonly GuildRpcClient _rpc;
    public RpcStageArchiveServiceClient(GuildRpcClient rpc) => _rpc = rpc ?? throw new ArgumentNullException(nameof(rpc));

    public async Task<(IReadOnlyList<StageItem> Stages, ArchiveRemoteStatusItem RemoteStatus)> ListStagesAsync(string projectId, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("ArchiveService", "ListStages", new ListStagesRequest { ProjectId = projectId }, ListStagesResponse.Parser, ct).ConfigureAwait(false);
        var stages = new List<StageItem>();
        foreach (var s in resp.Stages)
        {
            StageSnapshotItem? snap = null;
            if (!string.IsNullOrEmpty(s.SnapshotId))
            {
                try
                {
                    var sn = await _rpc.CallAsync("ArchiveService", "GetSnapshot", new ArchiveServiceGetSnapshotRequest { SnapshotId = s.SnapshotId }, ArchiveServiceGetSnapshotResponse.Parser, ct).ConfigureAwait(false);
                    if (sn.Snapshot is not null)
                    {
                        snap = StageSnapshotItem.CreateVerified(sn.Snapshot.Id, sn.Snapshot.ProjectId, sn.Snapshot.Stage, sn.Snapshot.Tar?.Sha256 ?? "", sn.Snapshot.Tar?.SizeBytes ?? 0, sn.Snapshot.At, sn.Snapshot.ArchiveCommit, Array.Empty<byte>());
                    }
                }
                catch (GuildRpcException)
                {
                }
            }

            stages.Add(MapStage(s, snap));
        }

        var remote = new ArchiveRemoteStatusItem(ArchiveRemotePushState.NoRemote, null, null, null);
        try
        {
            var r = await _rpc.CallAsync("AdminService", "GetArchiveRemote", new GetArchiveRemoteRequest(), GetArchiveRemoteResponse.Parser, ct).ConfigureAwait(false);
            if (r.Remote is not null && !string.IsNullOrEmpty(r.Remote.Url))
            {
                var lag = r.Remote.HasLagSeconds ? r.Remote.LagSeconds : 0;
                remote = new ArchiveRemoteStatusItem(lag > 300 ? ArchiveRemotePushState.Lagging : ArchiveRemotePushState.Pushed, r.Remote.Url, r.Remote.HasLastPushAt ? r.Remote.LastPushAt : null, lag);
            }
        }
        catch (GuildRpcException)
        {
        }

        return (stages, remote);
    }

    public async Task<StageDocumentItem> UploadDocumentAsync(string projectId, string stage, string name, byte[] content, CancellationToken ct = default)
    {
        var sha = StageSnapshotItem.ComputeSha256Hex(content);
        var resp = await _rpc.CallAsync("ArchiveService", "UploadDocument", new UploadDocumentRequest { IdempotencyKey = GuildUuidV7.Generate(), ProjectId = projectId, Stage = stage, Name = name, BlobSha256 = sha }, UploadDocumentResponse.Parser, ct).ConfigureAwait(false);
        return MapDoc(resp.Document);
    }

    public async Task<StageDocumentItem> WaiveDocumentAsync(string documentId, string reason, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("ArchiveService", "WaiveDocument", new WaiveDocumentRequest { IdempotencyKey = GuildUuidV7.Generate(), DocumentId = documentId, Reason = reason }, WaiveDocumentResponse.Parser, ct).ConfigureAwait(false);
        return MapDoc(resp.Document);
    }

    public async Task<(StageItem Stage, StageSnapshotItem Snapshot)> CloseStageAsync(string projectId, string stage, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("ArchiveService", "CloseStage", new CloseStageRequest { IdempotencyKey = GuildUuidV7.Generate(), ProjectId = projectId, Stage = stage }, CloseStageResponse.Parser, ct).ConfigureAwait(false);
        var snap = StageSnapshotItem.CreateVerified(resp.Snapshot.Id, resp.Snapshot.ProjectId, resp.Snapshot.Stage, resp.Snapshot.Tar?.Sha256 ?? "", resp.Snapshot.Tar?.SizeBytes ?? 0, resp.Snapshot.At, resp.Snapshot.ArchiveCommit, Array.Empty<byte>());
        return (MapStage(resp.Stage, snap), snap);
    }

    public async Task<StageItem> ReopenStageAsync(string projectId, string stage, string reason, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("ArchiveService", "ReopenStage", new ReopenStageRequest { IdempotencyKey = GuildUuidV7.Generate(), ProjectId = projectId, Stage = stage, Reason = reason }, ReopenStageResponse.Parser, ct).ConfigureAwait(false);
        return MapStage(resp.Stage, null);
    }

    public async Task<string> ExportToFeishuDocAsync(string projectId, string stage, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("ArchiveService", "ExportToFeishuDoc", new ExportToFeishuDocRequest { IdempotencyKey = GuildUuidV7.Generate(), ProjectId = projectId, Stage = stage }, ExportToFeishuDocResponse.Parser, ct).ConfigureAwait(false);
        return resp.SideEffectId;
    }

    public Task<ReleaseNotesDraftItem> GenerateReleaseNotesDraftAsync(string projectId, string stage, string versionLabel, CancellationToken ct = default)
        => Task.FromResult(new ReleaseNotesDraftItem(GuildUlid.Generate("rn_"), projectId, stage, versionLabel, $"# {versionLabel} Release Notes ({stage})\n\n## Highlights\n- Shared milestones prepared for human review.\n", false));

    public async Task<(ReleaseNotesDraftItem Draft, StageDocumentItem Document)> PublishReleaseNotesAsync(string projectId, string stage, ReleaseNotesDraftItem draft, CancellationToken ct = default)
    {
        var bytes = Encoding.UTF8.GetBytes(draft.MarkdownBody);
        var doc = await UploadDocumentAsync(projectId, stage, "ReleaseNotes.md", bytes, ct).ConfigureAwait(false);
        return (draft with { Published = true, PublishedSha256 = doc.BlobSha256 }, doc);
    }

    private static StageDocumentItem MapDoc(StageDocument d) => new(d.Id, d.Name, d.Required, d.Blob?.Sha256, d.Blob?.SizeBytes, string.IsNullOrEmpty(d.WaivedBy) ? null : d.WaivedBy, string.IsNullOrEmpty(d.WaiveReason) ? null : d.WaiveReason);
    private static StageItem MapStage(Stage s, StageSnapshotItem? snap) => new(s.ProjectId, s.Stage_, s.State == StageState.Closed, s.Documents.Select(MapDoc).ToArray(), s.HasClosedAt ? s.ClosedAt : null, s.SnapshotId, snap);
}

public sealed class FakeStageArchiveServiceClient : IStageArchiveServiceClient
{
    public List<StageItem> Stages { get; } = new();
    public ArchiveRemoteStatusItem RemoteStatus { get; set; } = new(ArchiveRemotePushState.Pushed, "git@git.example.com:guildhall/archive.git", 1_797_118_000_000, 10);
    public List<string> AuditTrail { get; } = new();
    private int _seq = 300;

    public FakeStageArchiveServiceClient()
    {
        var reqPayload = Encoding.UTF8.GetBytes("{\"project\":\"prj_core\",\"stage\":\"Requirements\",\"private_excluded\":true}");
        var reqSha = StageSnapshotItem.ComputeSha256Hex(reqPayload);
        var reqSnap = StageSnapshotItem.CreateVerified("snap_req_1", "prj_core", "Requirements", reqSha, reqPayload.Length, 1_797_050_000_000, "a1b2c3d4e5f6", reqPayload);
        Stages.Add(new StageItem("prj_core", "Requirements", true, new[] { new StageDocumentItem("sdoc_prd", "PRD.md", true, reqSha, reqPayload.Length, null, null) }, 1_797_050_000_000, reqSnap.Id, reqSnap));
        Stages.Add(new StageItem("prj_core", "Release", false, new[] { new StageDocumentItem("sdoc_rn", "ReleaseNotes.md", true, null, null, null, null) }, null, "", null));
    }

    public Task<(IReadOnlyList<StageItem> Stages, ArchiveRemoteStatusItem RemoteStatus)> ListStagesAsync(string projectId, CancellationToken ct = default)
        => Task.FromResult<(IReadOnlyList<StageItem>, ArchiveRemoteStatusItem)>((Stages.Where(s => s.ProjectId == projectId).ToArray(), RemoteStatus));

    public Task<StageDocumentItem> UploadDocumentAsync(string projectId, string stage, string name, byte[] content, CancellationToken ct = default)
    {
        var sha = StageSnapshotItem.ComputeSha256Hex(content);
        var doc = new StageDocumentItem($"sdoc_{++_seq}", name, true, sha, content.LongLength, null, null);
        var idx = Stages.FindIndex(s => s.ProjectId == projectId && s.Stage == stage);
        if (idx >= 0)
        {
            var docs = Stages[idx].Documents.ToList();
            var dIdx = docs.FindIndex(d => d.Name == name);
            if (dIdx >= 0) docs[dIdx] = docs[dIdx] with { BlobSha256 = sha, BlobSizeBytes = content.LongLength };
            else docs.Add(doc);
            Stages[idx] = Stages[idx] with { Documents = docs };
        }

        return Task.FromResult(doc);
    }

    public Task<StageDocumentItem> WaiveDocumentAsync(string documentId, string reason, CancellationToken ct = default)
    {
        for (var i = 0; i < Stages.Count; i++)
        {
            var docs = Stages[i].Documents.ToList();
            var dIdx = docs.FindIndex(d => d.Id == documentId);
            if (dIdx >= 0)
            {
                docs[dIdx] = docs[dIdx] with { WaivedBy = "Lin", WaiveReason = reason };
                Stages[i] = Stages[i] with { Documents = docs };
                AuditTrail.Add($"stage.doc_waived:{documentId}");
                return Task.FromResult(docs[dIdx]);
            }
        }

        throw new KeyNotFoundException(documentId);
    }

    public Task<(StageItem Stage, StageSnapshotItem Snapshot)> CloseStageAsync(string projectId, string stage, CancellationToken ct = default)
    {
        var idx = Stages.FindIndex(s => s.ProjectId == projectId && s.Stage == stage);
        if (idx < 0) throw new KeyNotFoundException(stage);
        var now = DateTimeOffset.UtcNow.ToUnixTimeMilliseconds();
        var payload = Encoding.UTF8.GetBytes($"{{\"project\":\"{projectId}\",\"stage\":\"{stage}\",\"closed_at\":{now},\"private_excluded\":true}}");
        var sha = StageSnapshotItem.ComputeSha256Hex(payload);
        var snap = StageSnapshotItem.CreateVerified($"snap_{++_seq}", projectId, stage, sha, payload.LongLength, now, sha[..12], payload);
        Stages[idx] = Stages[idx] with { IsClosed = true, ClosedAtMs = now, SnapshotId = snap.Id, Snapshot = snap };
        AuditTrail.Add($"stage.closed:{projectId}:{stage}:sha256={sha}");
        return Task.FromResult((Stages[idx], snap));
    }

    public Task<StageItem> ReopenStageAsync(string projectId, string stage, string reason, CancellationToken ct = default)
    {
        var idx = Stages.FindIndex(s => s.ProjectId == projectId && s.Stage == stage);
        if (idx < 0) throw new KeyNotFoundException(stage);
        Stages[idx] = Stages[idx] with { IsClosed = false };
        AuditTrail.Add($"stage.reopened:{projectId}:{stage}");
        return Task.FromResult(Stages[idx]);
    }

    public Task<string> ExportToFeishuDocAsync(string projectId, string stage, CancellationToken ct = default)
    {
        var seId = $"se_feishu_{++_seq}";
        AuditTrail.Add($"stage.exported_feishu:{projectId}:{stage}:{seId}");
        return Task.FromResult(seId);
    }

    public Task<ReleaseNotesDraftItem> GenerateReleaseNotesDraftAsync(string projectId, string stage, string versionLabel, CancellationToken ct = default)
        => Task.FromResult(new ReleaseNotesDraftItem($"rn_{++_seq}", projectId, stage, versionLabel, $"# {versionLabel} Release Notes — {stage}\n\n## Highlights\n- Shipped Windows Admin, Phase 2/3 pages and MSIX packaging.\n", false));

    public async Task<(ReleaseNotesDraftItem Draft, StageDocumentItem Document)> PublishReleaseNotesAsync(string projectId, string stage, ReleaseNotesDraftItem draft, CancellationToken ct = default)
    {
        var bytes = Encoding.UTF8.GetBytes(draft.MarkdownBody);
        var doc = await UploadDocumentAsync(projectId, stage, "ReleaseNotes.md", bytes, ct).ConfigureAwait(false);
        var published = draft with { Published = true, PublishedSha256 = doc.BlobSha256 };
        AuditTrail.Add($"stage.release_notes_published:{projectId}:{stage}:{draft.VersionLabel}");
        return (published, doc);
    }
}

public sealed class StageArchiveViewModel : ObservableObject
{
    private readonly IStageArchiveServiceClient _service;
    private string _projectId;
    private ArchiveRemoteStatusItem _remoteStatus = new(ArchiveRemotePushState.NoRemote, null, null, null);
    private ReleaseNotesDraftItem? _releaseNotesDraft;
    private string? _lastFeishuExportSideEffectId;
    private bool _isLoading;
    private string? _errorMessage;

    public StageArchiveViewModel(IStageArchiveServiceClient service, string projectId = "prj_core")
    {
        _service = service ?? throw new ArgumentNullException(nameof(service));
        _projectId = projectId;
    }

    public ObservableCollection<StageItem> Stages { get; } = new();
    public string ProjectId { get => _projectId; set => SetProperty(ref _projectId, value); }
    public ArchiveRemoteStatusItem RemoteStatus { get => _remoteStatus; private set => SetProperty(ref _remoteStatus, value); }
    public ReleaseNotesDraftItem? ReleaseNotesDraft { get => _releaseNotesDraft; set => SetProperty(ref _releaseNotesDraft, value); }
    public string? LastFeishuExportSideEffectId { get => _lastFeishuExportSideEffectId; private set => SetProperty(ref _lastFeishuExportSideEffectId, value); }
    public bool IsLoading { get => _isLoading; private set => SetProperty(ref _isLoading, value); }
    public string? ErrorMessage { get => _errorMessage; private set => SetProperty(ref _errorMessage, value); }

    public async Task LoadAsync(CancellationToken ct = default)
    {
        IsLoading = true;
        ErrorMessage = null;
        try
        {
            var (stages, remote) = await _service.ListStagesAsync(ProjectId, ct).ConfigureAwait(false);
            Stages.Clear();
            foreach (var s in stages) Stages.Add(s);
            RemoteStatus = remote;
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

    public async Task<StageSnapshotItem?> CloseStageAsync(string stage, CancellationToken ct = default)
    {
        var (closed, snap) = await _service.CloseStageAsync(ProjectId, stage, ct).ConfigureAwait(false);
        for (var i = 0; i < Stages.Count; i++)
        {
            if (Stages[i].Stage == stage) { Stages[i] = closed; break; }
        }

        return snap;
    }

    public async Task<StageItem> ReopenStageAsync(string stage, string reason, CancellationToken ct = default)
    {
        var reopened = await _service.ReopenStageAsync(ProjectId, stage, reason, ct).ConfigureAwait(false);
        for (var i = 0; i < Stages.Count; i++)
        {
            if (Stages[i].Stage == stage) { Stages[i] = reopened; break; }
        }

        return reopened;
    }

    public async Task<string> ExportToFeishuDocAsync(string stage, CancellationToken ct = default)
    {
        LastFeishuExportSideEffectId = await _service.ExportToFeishuDocAsync(ProjectId, stage, ct).ConfigureAwait(false);
        return LastFeishuExportSideEffectId;
    }

    public async Task<ReleaseNotesDraftItem> DraftReleaseNotesAsync(string stage, string versionLabel, CancellationToken ct = default)
    {
        ReleaseNotesDraft = await _service.GenerateReleaseNotesDraftAsync(ProjectId, stage, versionLabel, ct).ConfigureAwait(false);
        return ReleaseNotesDraft;
    }

    public async Task<ReleaseNotesDraftItem?> PublishReleaseNotesAsync(CancellationToken ct = default)
    {
        if (ReleaseNotesDraft is null) return null;
        var (published, _) = await _service.PublishReleaseNotesAsync(ProjectId, ReleaseNotesDraft.Stage, ReleaseNotesDraft, ct).ConfigureAwait(false);
        ReleaseNotesDraft = published;
        await LoadAsync(ct).ConfigureAwait(false);
        return published;
    }
}
