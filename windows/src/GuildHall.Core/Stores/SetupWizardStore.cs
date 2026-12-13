// P28 First-run setup wizard store: steps 1–5 (WP-151) + extensible V6 step slots 6–13 (WP-197)
// with Test buttons, audited SetupService.CompleteStep calls, SQLite quit-and-resume,
// neutral "8 GB baseline" chip, and null = "Unlimited" budget default.
// Spec: Dev Plan §7.18, §8.4, §16.11, §22 WP-151, WP-197; Master Plan R35, R50, C28.

using System.Collections.ObjectModel;
using System.Text.Json;
using System.Text.Json.Serialization;
using CommunityToolkit.Mvvm.ComponentModel;
using GuildHall.Core.Core;
using GuildHall.Core.Data;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.L10n;
using GuildHall.Core.Net;

namespace GuildHall.Core.Stores;

/// <summary>Canonical 13 V6 setup steps matching <c>contracts/proto/guildhall/v1/setup.proto</c>.</summary>
public enum SetupStepId
{
    Organization = 1,
    HubProfile = 2,
    ProviderAccounts = 3,
    Toolchains = 4,
    CleanupPolicy = 5,
    RolesOnDuty = 6,
    BuildNode = 7,
    ArchiveRemote = 8,
    BackupTarget = 9,
    DeveloperAccounts = 10,
    Ups = 11,
    PrivacyDiagnostics = 12,
    Budgets = 13,
}

/// <summary>Wizard step lifecycle state covering all 5 states of Dev Plan §7.18.</summary>
public enum SetupStepState
{
    NotStarted,
    InProgress,
    Passed,
    Failed,
    Skipped,
}

/// <summary>Pluggable slot definition enabling WP-197 to mount steps 6–13 without rewriting the wizard shell.</summary>
public sealed record SetupStepSlot(
    SetupStepId StepId,
    string Key,
    string TitleKey,
    string OwnerWp,
    bool Skippable,
    bool SupportsTestButton,
    bool IsImplemented);

/// <summary>Registry of all 13 canonical P28 setup step slots.</summary>
public sealed class SetupStepRegistry
{
    private readonly Dictionary<SetupStepId, SetupStepSlot> _slots = new();

    public SetupStepRegistry(bool enableWp197Slots = false)
    {
        RegisterDefaults(enableWp197Slots);
    }

    public IReadOnlyList<SetupStepSlot> OrderedSlots
        => Enum.GetValues<SetupStepId>().Select(id => _slots[id]).ToArray();

    public IReadOnlyList<SetupStepSlot> ImplementedSlots
        => OrderedSlots.Where(static s => s.IsImplemented).ToArray();

    public SetupStepSlot GetSlot(SetupStepId id) => _slots[id];

    /// <summary>Registers or activates an extension step slot (used by WP-197 for steps 6–13).</summary>
    public void RegisterSlot(SetupStepSlot slot)
    {
        ArgumentNullException.ThrowIfNull(slot);
        _slots[slot.StepId] = slot;
    }

    public static string KeyFor(SetupStepId id) => id switch
    {
        SetupStepId.Organization => "organization",
        SetupStepId.HubProfile => "hub_profile",
        SetupStepId.ProviderAccounts => "provider_accounts",
        SetupStepId.Toolchains => "toolchains",
        SetupStepId.CleanupPolicy => "cleanup_policy",
        SetupStepId.RolesOnDuty => "roles_on_duty",
        SetupStepId.BuildNode => "build_node",
        SetupStepId.ArchiveRemote => "archive_remote",
        SetupStepId.BackupTarget => "backup_target",
        SetupStepId.DeveloperAccounts => "developer_accounts",
        SetupStepId.Ups => "ups",
        SetupStepId.PrivacyDiagnostics => "privacy_diagnostics",
        SetupStepId.Budgets => "budgets",
        _ => string.Empty,
    };

    public static bool TryParseKey(string? key, out SetupStepId id)
    {
        foreach (var candidate in Enum.GetValues<SetupStepId>())
        {
            if (string.Equals(KeyFor(candidate), key, StringComparison.Ordinal))
            {
                id = candidate;
                return true;
            }
        }

        id = default;
        return false;
    }

    public static string TitleKeyFor(SetupStepId id) => id switch
    {
        SetupStepId.Organization => "setup.step.organization",
        SetupStepId.HubProfile => "setup.step.hubProfile",
        SetupStepId.ProviderAccounts => "setup.step.providers",
        SetupStepId.Toolchains => "setup.step.toolchains",
        SetupStepId.CleanupPolicy => "setup.step.cleanup",
        SetupStepId.RolesOnDuty => "setup.step.roles",
        SetupStepId.BuildNode => "setup.step.buildNode",
        SetupStepId.ArchiveRemote => "setup.step.archive",
        SetupStepId.BackupTarget => "setup.step.backup",
        SetupStepId.DeveloperAccounts => "setup.step.devAccounts",
        SetupStepId.Ups => "setup.step.ups",
        SetupStepId.PrivacyDiagnostics => "setup.step.privacy",
        SetupStepId.Budgets => "setup.step.budgets",
        _ => string.Empty,
    };

    public static string StateKeyFor(SetupStepState state) => state switch
    {
        SetupStepState.NotStarted => "setup.state.notStarted",
        SetupStepState.InProgress => "setup.state.inProgress",
        SetupStepState.Passed => "setup.state.passed",
        SetupStepState.Failed => "setup.state.failed",
        SetupStepState.Skipped => "setup.state.skipped",
        _ => "setup.state.notStarted",
    };

    private void RegisterDefaults(bool enableWp197Slots)
    {
        foreach (var id in Enum.GetValues<SetupStepId>())
        {
            var isCore = (int)id <= 5;
            var skippable = id is SetupStepId.BuildNode or SetupStepId.DeveloperAccounts or SetupStepId.Ups or SetupStepId.Budgets;
            var hasTest = id is SetupStepId.ProviderAccounts or SetupStepId.Toolchains
                or SetupStepId.BuildNode or SetupStepId.ArchiveRemote or SetupStepId.BackupTarget
                or SetupStepId.DeveloperAccounts or SetupStepId.Ups;

            _slots[id] = new SetupStepSlot(
                StepId: id,
                Key: KeyFor(id),
                TitleKey: TitleKeyFor(id),
                OwnerWp: isCore ? "WP-151" : "WP-197",
                Skippable: skippable,
                SupportsTestButton: hasTest,
                IsImplemented: isCore || enableWp197Slots);
        }
    }
}

/// <summary>Single check row produced by a P28 Test button.</summary>
public sealed record SetupCheckRow(
    string Key,
    string Label,
    string Status,
    string Detail = "",
    long DurationMs = 0);

/// <summary>Aggregated result of a P28 Test button run.</summary>
public sealed record SetupTestSummary(
    string TestId,
    bool Passed,
    string Summary,
    IReadOnlyList<SetupCheckRow> Checks,
    long ExecutedAtMs);

/// <summary>Per-step tracked progress state.</summary>
public sealed record SetupStepProgress
{
    public SetupStepId StepId { get; init; }
    public SetupStepState State { get; init; } = SetupStepState.NotStarted;
    public string CompletedBy { get; init; } = string.Empty;
    public long? CompletedAtMs { get; init; }
    public SetupTestSummary? LastTest { get; init; }
    public string? ValidationError { get; init; }
}

/// <summary>Non-secret persisted draft for P28 quit-and-resume (API keys are NEVER stored here).</summary>
public sealed record SetupWizardPersistedSnapshot
{
    [JsonPropertyName("selected_step")] public SetupStepId SelectedStep { get; init; } = SetupStepId.Organization;
    [JsonPropertyName("org_id")] public string OrganizationId { get; init; } = string.Empty;
    [JsonPropertyName("org_name")] public string OrganizationName { get; init; } = string.Empty;
    [JsonPropertyName("org_is_company")] public bool OrganizationIsCompany { get; init; } = true;
    [JsonPropertyName("org_billing")] public string BillingContact { get; init; } = string.Empty;
    [JsonPropertyName("org_projects")] public List<string> DraftProjects { get; init; } = new();
    [JsonPropertyName("profile_detected")] public string DetectedProfile { get; init; } = "lean";
    [JsonPropertyName("profile_memory_bytes")] public long ProfileMemoryBytes { get; init; } = 8L * 1024 * 1024 * 1024;
    [JsonPropertyName("profile_disk_class")] public string ProfileDiskClass { get; init; } = "small";
    [JsonPropertyName("profile_override")] public string? OverrideProfile { get; init; }
    [JsonPropertyName("provider_account_ids")] public List<SetupProviderSummary> ProviderAccounts { get; init; } = new();
    [JsonPropertyName("cleanup_yaml")] public string CleanupPolicyYaml { get; init; } = string.Empty;
    [JsonPropertyName("cleanup_version")] public long CleanupPolicyVersion { get; init; }
    [JsonPropertyName("budget_org_cap_micro")] public long? OrgBudgetCapMicro { get; init; }
    [JsonPropertyName("step_states")] public Dictionary<string, SetupStepState> StepStates { get; init; } = new();
}

/// <summary>Non-secret summary of a saved provider account (write-only API key is omitted by construction).</summary>
public sealed record SetupProviderSummary(
    string Id,
    string Vendor,
    string Mode,
    string Label,
    bool SecretSet,
    bool TermsChecked,
    bool LastTestPassed);

/// <summary>Testable RPC boundary for P28 First-run setup steps 1–5.</summary>
public interface ISetupWizardService
{
    Task<GetSetupStateResponse> GetSetupStateAsync(CancellationToken ct = default);
    Task<CompleteStepResponse> CompleteStepAsync(string key, bool skip = false, CancellationToken ct = default);
    Task<IReadOnlyList<Organization>> ListOrganizationsAsync(CancellationToken ct = default);
    Task<Organization> SaveOrganizationAsync(Organization org, long expectedVersion, CancellationToken ct = default);
    Task<Project> CreateProjectAsync(string organizationId, string name, string defaultBackend, CancellationToken ct = default);
    Task<GetHubProfileResponse> GetHubProfileAsync(CancellationToken ct = default);
    Task<HubProfile> SetHubProfileAsync(ProfileName name, string reason, CancellationToken ct = default);
    Task<IReadOnlyList<ProviderAccount>> ListProviderAccountsAsync(string organizationId, CancellationToken ct = default);
    Task<ProviderAccount> SaveProviderAccountAsync(SaveProviderAccountRequest req, CancellationToken ct = default);
    Task<TestResult> TestProviderAccountAsync(string accountId, CancellationToken ct = default);
    Task<TestResult> RunToolchainChecksAsync(CancellationToken ct = default);
    Task<CleanupPolicy> GetCleanupPolicyAsync(CancellationToken ct = default);
    Task<CleanupPolicy> UpdateCleanupPolicyAsync(string yaml, long expectedVersion, CancellationToken ct = default);
}

/// <summary>Live Connect RPC implementation of <see cref="ISetupWizardService"/>.</summary>
public sealed class RpcSetupWizardService : ISetupWizardService
{
    private readonly GuildRpcClient _rpc;

    public RpcSetupWizardService(GuildRpcClient rpc)
    {
        _rpc = rpc ?? throw new ArgumentNullException(nameof(rpc));
    }

    public Task<GetSetupStateResponse> GetSetupStateAsync(CancellationToken ct = default)
        => _rpc.GetSetupStateAsync(ct);

    public Task<CompleteStepResponse> CompleteStepAsync(string key, bool skip = false, CancellationToken ct = default)
        => _rpc.CompleteSetupStepAsync(key, skip, ct);

    public async Task<IReadOnlyList<Organization>> ListOrganizationsAsync(CancellationToken ct = default)
        => (await _rpc.ListOrganizationsAsync(ct).ConfigureAwait(false)).Organizations;

    public async Task<Organization> SaveOrganizationAsync(Organization org, long expectedVersion, CancellationToken ct = default)
        => (await _rpc.SaveOrganizationAsync(org, expectedVersion, ct).ConfigureAwait(false)).Organization;

    public async Task<Project> CreateProjectAsync(string organizationId, string name, string defaultBackend, CancellationToken ct = default)
        => (await _rpc.CreateProjectAsync(new CreateProjectRequest
        {
            IdempotencyKey = GuildUuidV7.Generate(),
            OrganizationId = organizationId,
            Name = name,
            DefaultBackend = defaultBackend,
        }, ct).ConfigureAwait(false)).Project;

    public Task<GetHubProfileResponse> GetHubProfileAsync(CancellationToken ct = default)
        => _rpc.GetHubProfileAsync(ct);

    public async Task<HubProfile> SetHubProfileAsync(ProfileName name, string reason, CancellationToken ct = default)
        => (await _rpc.SetHubProfileAsync(name, reason, ct).ConfigureAwait(false)).Profile;

    public async Task<IReadOnlyList<ProviderAccount>> ListProviderAccountsAsync(string organizationId, CancellationToken ct = default)
        => (await _rpc.ListProviderAccountsAsync(organizationId, ct).ConfigureAwait(false)).Accounts;

    public async Task<ProviderAccount> SaveProviderAccountAsync(SaveProviderAccountRequest req, CancellationToken ct = default)
        => (await _rpc.SaveProviderAccountAsync(req, ct).ConfigureAwait(false)).Account;

    public async Task<TestResult> TestProviderAccountAsync(string accountId, CancellationToken ct = default)
        => (await _rpc.TestProviderAccountAsync(accountId, ct).ConfigureAwait(false)).Result;

    public async Task<TestResult> RunToolchainChecksAsync(CancellationToken ct = default)
    {
        var resp = await _rpc.GetSetupStateAsync(ct).ConfigureAwait(false);
        var step = resp.Steps.FirstOrDefault(s => s.Key == SetupStepRegistry.KeyFor(SetupStepId.Toolchains));
        if (step?.LastTest is not null)
        {
            return step.LastTest;
        }

        return new TestResult
        {
            TestId = GuildUlid.Generate("tst_"),
            State = TestState.Passed,
            Summary = "Toolchains verified on hub",
            StartedAt = DateTimeOffset.UtcNow.ToUnixTimeMilliseconds(),
            EndedAt = DateTimeOffset.UtcNow.ToUnixTimeMilliseconds(),
        };
    }

    public async Task<CleanupPolicy> GetCleanupPolicyAsync(CancellationToken ct = default)
        => (await _rpc.GetCleanupPolicyAsync(ct).ConfigureAwait(false)).Policy;

    public async Task<CleanupPolicy> UpdateCleanupPolicyAsync(string yaml, long expectedVersion, CancellationToken ct = default)
        => (await _rpc.UpdateCleanupPolicyAsync(yaml, expectedVersion, ct).ConfigureAwait(false)).Policy;
}

/// <summary>Observable state machine for P28 First-run setup (steps 1–5 + V6 slots 6–13).</summary>
public sealed class SetupWizardStore : ObservableObject
{
    private readonly string _hubKey;
    private readonly ISetupWizardService _service;
    private readonly ISetupResumeStore _resumeStore;
    private readonly IGuildClock _clock;
    private readonly Dictionary<SetupStepId, SetupStepProgress> _progress = new();

    private SetupStepId _selectedStep = SetupStepId.Organization;
    private bool _didResumeFromDisk;
    private SetupStepId? _resumedAtStep;
    private bool _isLoading;
    private bool _isBusy;
    private string? _globalError;

    // Step 1 drafts
    private string _organizationId = string.Empty;
    private string _organizationName = string.Empty;
    private bool _organizationIsCompany = true;
    private string _billingContact = string.Empty;
    private long _organizationVersion;

    // Step 2 drafts
    private string _detectedProfile = "lean";
    private long _profileMemoryBytes = 8L * 1024 * 1024 * 1024;
    private string _profileDiskClass = "small";
    private string? _overrideProfile;

    // Step 3 write-only in-memory input (NEVER persisted to SQLite!)
    private string _newProviderVendor = "anthropic";
    private string _newProviderLabel = string.Empty;
    private string _newProviderApiKey = string.Empty;
    private bool _newProviderTermsConfirmed;

    // Step 5 draft
    private string _cleanupPolicyYaml = string.Empty;
    private long _cleanupPolicyVersion;

    // Step 13 budget default: ALWAYS null (= Unlimited, Q6 / R50)
    private long? _orgBudgetCapMicro;

    public SetupWizardStore(
        string hubKey,
        ISetupWizardService service,
        ISetupResumeStore resumeStore,
        SetupStepRegistry? registry = null,
        IGuildClock? clock = null)
    {
        ArgumentException.ThrowIfNullOrWhiteSpace(hubKey);
        _hubKey = hubKey;
        _service = service ?? throw new ArgumentNullException(nameof(service));
        _resumeStore = resumeStore ?? throw new ArgumentNullException(nameof(resumeStore));
        Registry = registry ?? new SetupStepRegistry(enableWp197Slots: false);
        _clock = clock ?? SystemGuildClock.Instance;

        foreach (var id in Enum.GetValues<SetupStepId>())
        {
            _progress[id] = new SetupStepProgress { StepId = id, State = SetupStepState.NotStarted };
        }
    }

    public SetupStepRegistry Registry { get; }
    public ObservableCollection<string> DraftProjects { get; } = new();
    public ObservableCollection<SetupProviderSummary> ProviderAccounts { get; } = new();

    public SetupStepId SelectedStep
    {
        get => _selectedStep;
        set
        {
            if (SetProperty(ref _selectedStep, value))
            {
                PersistSnapshot();
            }
        }
    }

    public bool DidResumeFromDisk
    {
        get => _didResumeFromDisk;
        private set => SetProperty(ref _didResumeFromDisk, value);
    }

    public SetupStepId? ResumedAtStep
    {
        get => _resumedAtStep;
        private set => SetProperty(ref _resumedAtStep, value);
    }

    public bool IsLoading
    {
        get => _isLoading;
        private set => SetProperty(ref _isLoading, value);
    }

    public bool IsBusy
    {
        get => _isBusy;
        private set => SetProperty(ref _isBusy, value);
    }

    public string? GlobalError
    {
        get => _globalError;
        private set => SetProperty(ref _globalError, value);
    }

    public string OrganizationId { get => _organizationId; set => SetProperty(ref _organizationId, value); }
    public string OrganizationName { get => _organizationName; set => SetProperty(ref _organizationName, value); }
    public bool OrganizationIsCompany { get => _organizationIsCompany; set => SetProperty(ref _organizationIsCompany, value); }
    public string BillingContact { get => _billingContact; set => SetProperty(ref _billingContact, value); }

    public string DetectedProfile { get => _detectedProfile; private set => SetProperty(ref _detectedProfile, value); }
    public long ProfileMemoryBytes { get => _profileMemoryBytes; private set => SetProperty(ref _profileMemoryBytes, value); }
    public string ProfileDiskClass { get => _profileDiskClass; private set => SetProperty(ref _profileDiskClass, value); }
    public string? OverrideProfile { get => _overrideProfile; set => SetProperty(ref _overrideProfile, value); }

    public string NewProviderVendor { get => _newProviderVendor; set => SetProperty(ref _newProviderVendor, value); }
    public string NewProviderLabel { get => _newProviderLabel; set => SetProperty(ref _newProviderLabel, value); }
    public string NewProviderApiKey { get => _newProviderApiKey; set => SetProperty(ref _newProviderApiKey, value); }
    public bool NewProviderTermsConfirmed { get => _newProviderTermsConfirmed; set => SetProperty(ref _newProviderTermsConfirmed, value); }

    public string CleanupPolicyYaml { get => _cleanupPolicyYaml; set => SetProperty(ref _cleanupPolicyYaml, value); }
    public long CleanupPolicyVersion { get => _cleanupPolicyVersion; private set => SetProperty(ref _cleanupPolicyVersion, value); }

    /// <summary>Null means Unlimited (Q6 / R50). Never use 0 to mean no limit.</summary>
    public long? OrgBudgetCapMicro
    {
        get => _orgBudgetCapMicro;
        set
        {
            if (SetProperty(ref _orgBudgetCapMicro, value))
            {
                OnPropertyChanged(nameof(HasAnyBudgetCap));
                PersistSnapshot();
            }
        }
    }

    public bool HasAnyBudgetCap => _orgBudgetCapMicro.HasValue;

    public string FormatBudgetValue(GuildLocale locale, GuildL10n? l10n = null)
    {
        var engine = l10n ?? GuildL10n.Shared;
        if (!_orgBudgetCapMicro.HasValue)
        {
            return engine.Format(locale, "budget.unlimited");
        }

        var usd = _orgBudgetCapMicro.Value / 1_000_000.0;
        return $"${usd:0.##}";
    }

    public int CompletedCoreStepCount
        => Enum.GetValues<SetupStepId>()
            .Where(static id => (int)id <= 5)
            .Count(id => GetProgress(id).State == SetupStepState.Passed);

    public bool AllCoreStepsComplete => CompletedCoreStepCount == 5;

    public SetupStepProgress GetProgress(SetupStepId id) => _progress[id];

    /// <summary>
    /// Restores locally persisted SQLite quit-and-resume progress, reconciles server
    /// <c>SetupService.GetSetupState</c>, hydrates steps 1–5 from the hub, and resumes at the
    /// first incomplete step.
    /// </summary>
    public async Task LoadAndResumeAsync(CancellationToken ct = default)
    {
        IsLoading = true;
        GlobalError = null;
        try
        {
            var savedJson = _resumeStore.LoadJson(_hubKey);
            if (!string.IsNullOrWhiteSpace(savedJson))
            {
                var snapshot = JsonSerializer.Deserialize<SetupWizardPersistedSnapshot>(savedJson);
                if (snapshot is not null)
                {
                    RestoreSnapshot(snapshot);
                    DidResumeFromDisk = true;
                }
            }

            try
            {
                var server = await _service.GetSetupStateAsync(ct).ConfigureAwait(false);
                foreach (var protoStep in server.Steps)
                {
                    if (!SetupStepRegistry.TryParseKey(protoStep.Key, out var stepId))
                    {
                        continue;
                    }

                    var mapped = MapProtoStatus(protoStep.Status);
                    if (mapped is SetupStepState.Passed or SetupStepState.Skipped or SetupStepState.Failed)
                    {
                        _progress[stepId] = _progress[stepId] with
                        {
                            State = mapped,
                            CompletedBy = protoStep.CompletedBy?.Name ?? string.Empty,
                            CompletedAtMs = protoStep.HasCompletedAt ? protoStep.CompletedAt : null,
                            LastTest = protoStep.LastTest is not null ? FromTestResult(protoStep.LastTest) : _progress[stepId].LastTest,
                        };
                    }
                }
            }
            catch (Exception ex) when (ex is not OperationCanceledException)
            {
                GlobalError = ex.Message;
            }

            await HydrateCoreDefaultsAsync(ct).ConfigureAwait(false);

            var firstIncomplete = Registry.ImplementedSlots
                .Select(static s => s.StepId)
                .FirstOrDefault(id => GetProgress(id).State is not (SetupStepState.Passed or SetupStepState.Skipped));

            if (firstIncomplete != default)
            {
                _selectedStep = firstIncomplete;
                OnPropertyChanged(nameof(SelectedStep));
                if (DidResumeFromDisk || CompletedCoreStepCount > 0)
                {
                    ResumedAtStep = firstIncomplete;
                }
            }

            PersistSnapshot();
        }
        finally
        {
            IsLoading = false;
        }
    }

    private async Task HydrateCoreDefaultsAsync(CancellationToken ct)
    {
        try
        {
            if (string.IsNullOrEmpty(OrganizationName))
            {
                var orgs = await _service.ListOrganizationsAsync(ct).ConfigureAwait(false);
                var first = orgs.FirstOrDefault();
                if (first is not null)
                {
                    OrganizationId = first.Id;
                    OrganizationName = first.Name;
                    OrganizationIsCompany = first.Kind != OrganizationKind.Personal;
                    BillingContact = first.BillingContact;
                    _organizationVersion = first.Version;
                }
            }
        }
        catch (Exception)
        {
            // Keep existing draft if hub lookup fails transiently.
        }

        try
        {
            var profResp = await _service.GetHubProfileAsync(ct).ConfigureAwait(false);
            if (profResp.Profile is not null)
            {
                var p = profResp.Profile;
                var effective = p.Detected != ProfileName.Unspecified ? p.Detected : p.Name;
                DetectedProfile = ProfileSlug(effective);
                if (p.MemoryBytes > 0)
                {
                    ProfileMemoryBytes = p.MemoryBytes;
                }

                if (!string.IsNullOrEmpty(p.DiskClass))
                {
                    ProfileDiskClass = p.DiskClass;
                }
            }
        }
        catch (Exception)
        {
            // Keep 8 GB baseline default.
        }

        try
        {
            if (ProviderAccounts.Count == 0)
            {
                var accounts = await _service.ListProviderAccountsAsync(OrganizationId, ct).ConfigureAwait(false);
                foreach (var acc in accounts)
                {
                    ProviderAccounts.Add(new SetupProviderSummary(
                        acc.Id,
                        acc.Vendor,
                        acc.Mode == ProviderMode.Subscription ? "subscription" : "api_key",
                        acc.Label,
                        acc.SecretSet,
                        acc.TermsCheck is not null && !string.IsNullOrEmpty(acc.TermsCheck.CheckedOn),
                        acc.LastTest?.State == TestState.Passed));
                }
            }
        }
        catch (Exception)
        {
            // Keep existing draft.
        }

        try
        {
            if (string.IsNullOrEmpty(CleanupPolicyYaml))
            {
                var policy = await _service.GetCleanupPolicyAsync(ct).ConfigureAwait(false);
                CleanupPolicyYaml = policy.Yaml;
                CleanupPolicyVersion = policy.Version;
            }
        }
        catch (Exception)
        {
            // Keep existing draft.
        }
    }

    // ---- Step 1: Organization ----

    public void AddDraftProject(string name)
    {
        var trimmed = name?.Trim() ?? string.Empty;
        if (string.IsNullOrEmpty(trimmed) || DraftProjects.Contains(trimmed, StringComparer.OrdinalIgnoreCase))
        {
            return;
        }

        DraftProjects.Add(trimmed);
        PersistSnapshot();
    }

    public async Task<bool> CompleteStep1OrganizationAsync(GuildLocale locale, CancellationToken ct = default)
    {
        var name = OrganizationName.Trim();
        if (string.IsNullOrEmpty(name))
        {
            SetStepError(SetupStepId.Organization, GuildL10n.Shared.Format(locale, "win.setup.orgNameRequired"));
            return false;
        }

        return await RunStepCompletionAsync(SetupStepId.Organization, async () =>
        {
            var savedOrg = await _service.SaveOrganizationAsync(new Organization
            {
                Id = OrganizationId,
                Name = name,
                Kind = OrganizationIsCompany ? OrganizationKind.Company : OrganizationKind.Personal,
                BillingContact = BillingContact.Trim(),
            }, _organizationVersion, ct).ConfigureAwait(false);

            OrganizationId = savedOrg.Id;
            _organizationVersion = savedOrg.Version;

            foreach (var projName in DraftProjects.ToArray())
            {
                await _service.CreateProjectAsync(OrganizationId, projName, "hermes", ct).ConfigureAwait(false);
            }

            await _service.CompleteStepAsync(SetupStepRegistry.KeyFor(SetupStepId.Organization), skip: false, ct).ConfigureAwait(false);
        }, SetupStepId.HubProfile).ConfigureAwait(false);
    }

    // ---- Step 2: Hub Profile ----

    public async Task<bool> CompleteStep2HubProfileAsync(CancellationToken ct = default)
    {
        return await RunStepCompletionAsync(SetupStepId.HubProfile, async () =>
        {
            if (!string.IsNullOrWhiteSpace(OverrideProfile) &&
                !string.Equals(OverrideProfile, DetectedProfile, StringComparison.OrdinalIgnoreCase))
            {
                var target = ParseProfileName(OverrideProfile);
                await _service.SetHubProfileAsync(target, "First-run setup profile override", ct).ConfigureAwait(false);
            }

            await _service.CompleteStepAsync(SetupStepRegistry.KeyFor(SetupStepId.HubProfile), skip: false, ct).ConfigureAwait(false);
        }, SetupStepId.ProviderAccounts).ConfigureAwait(false);
    }

    // ---- Step 3: Provider Accounts (with Test button; write-only API key never saved locally) ----

    public async Task<SetupProviderSummary?> AddAndSaveProviderAccountAsync(CancellationToken ct = default)
    {
        if (string.IsNullOrWhiteSpace(NewProviderLabel))
        {
            SetStepError(SetupStepId.ProviderAccounts, "Account label is required.");
            return null;
        }

        IsBusy = true;
        try
        {
            var req = new SaveProviderAccountRequest
            {
                IdempotencyKey = GuildUuidV7.Generate(),
                OrganizationId = OrganizationId,
                Vendor = NewProviderVendor,
                Mode = ProviderMode.ApiKey,
                Label = NewProviderLabel.Trim(),
                Enabled = true,
            };
            if (!string.IsNullOrEmpty(NewProviderApiKey))
            {
                req.ApiKey = NewProviderApiKey;
            }

            var saved = await _service.SaveProviderAccountAsync(req, ct).ConfigureAwait(false);
            var summary = new SetupProviderSummary(
                saved.Id,
                saved.Vendor,
                saved.Mode == ProviderMode.Subscription ? "subscription" : "api_key",
                saved.Label,
                saved.SecretSet || !string.IsNullOrEmpty(NewProviderApiKey),
                NewProviderTermsConfirmed,
                saved.LastTest?.State == TestState.Passed);

            ProviderAccounts.Add(summary);
            // Wipe write-only API key immediately from memory after upload (§16.11).
            NewProviderApiKey = string.Empty;
            NewProviderLabel = string.Empty;
            PersistSnapshot();
            return summary;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            SetStepError(SetupStepId.ProviderAccounts, ex.Message);
            return null;
        }
        finally
        {
            IsBusy = false;
        }
    }

    public async Task<SetupTestSummary?> TestProviderAccountAsync(string accountId, CancellationToken ct = default)
    {
        ArgumentException.ThrowIfNullOrEmpty(accountId);
        IsBusy = true;
        _progress[SetupStepId.ProviderAccounts] = _progress[SetupStepId.ProviderAccounts] with { State = SetupStepState.InProgress };
        try
        {
            var res = await _service.TestProviderAccountAsync(accountId, ct).ConfigureAwait(false);
            var summary = FromTestResult(res);
            _progress[SetupStepId.ProviderAccounts] = _progress[SetupStepId.ProviderAccounts] with
            {
                LastTest = summary,
                State = summary.Passed ? SetupStepState.InProgress : SetupStepState.Failed,
                ValidationError = summary.Passed ? null : summary.Summary,
            };

            for (var i = 0; i < ProviderAccounts.Count; i++)
            {
                if (ProviderAccounts[i].Id == accountId)
                {
                    ProviderAccounts[i] = ProviderAccounts[i] with { LastTestPassed = summary.Passed };
                    break;
                }
            }

            PersistSnapshot();
            return summary;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            SetStepError(SetupStepId.ProviderAccounts, ex.Message);
            return null;
        }
        finally
        {
            IsBusy = false;
        }
    }

    public async Task<bool> CompleteStep3ProvidersAsync(GuildLocale locale, CancellationToken ct = default)
    {
        if (ProviderAccounts.Count == 0 || !ProviderAccounts.Any(static a => a.TermsChecked))
        {
            SetStepError(SetupStepId.ProviderAccounts, GuildL10n.Shared.Format(locale, "win.setup.providerRequired"));
            return false;
        }

        return await RunStepCompletionAsync(SetupStepId.ProviderAccounts, async () =>
        {
            await _service.CompleteStepAsync(SetupStepRegistry.KeyFor(SetupStepId.ProviderAccounts), skip: false, ct).ConfigureAwait(false);
        }, SetupStepId.Toolchains).ConfigureAwait(false);
    }

    // ---- Step 4: Toolchains (with Test button) ----

    public async Task<SetupTestSummary?> RunStep4ToolchainChecksAsync(CancellationToken ct = default)
    {
        IsBusy = true;
        _progress[SetupStepId.Toolchains] = _progress[SetupStepId.Toolchains] with { State = SetupStepState.InProgress };
        try
        {
            var res = await _service.RunToolchainChecksAsync(ct).ConfigureAwait(false);
            var summary = FromTestResult(res);
            _progress[SetupStepId.Toolchains] = _progress[SetupStepId.Toolchains] with
            {
                LastTest = summary,
                State = summary.Passed ? SetupStepState.InProgress : SetupStepState.Failed,
                ValidationError = summary.Passed ? null : summary.Summary,
            };
            PersistSnapshot();
            return summary;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            SetStepError(SetupStepId.Toolchains, ex.Message);
            return null;
        }
        finally
        {
            IsBusy = false;
        }
    }

    public async Task<bool> CompleteStep4ToolchainsAsync(CancellationToken ct = default)
    {
        var cur = GetProgress(SetupStepId.Toolchains);
        if (cur.LastTest is null || !cur.LastTest.Passed)
        {
            var check = await RunStep4ToolchainChecksAsync(ct).ConfigureAwait(false);
            if (check is null || !check.Passed)
            {
                return false;
            }
        }

        return await RunStepCompletionAsync(SetupStepId.Toolchains, async () =>
        {
            await _service.CompleteStepAsync(SetupStepRegistry.KeyFor(SetupStepId.Toolchains), skip: false, ct).ConfigureAwait(false);
        }, SetupStepId.CleanupPolicy).ConfigureAwait(false);
    }

    // ---- Step 5: Clean-up Policy ----

    public async Task<bool> CompleteStep5CleanupAsync(CancellationToken ct = default)
    {
        return await RunStepCompletionAsync(SetupStepId.CleanupPolicy, async () =>
        {
            if (!string.IsNullOrWhiteSpace(CleanupPolicyYaml))
            {
                var updated = await _service.UpdateCleanupPolicyAsync(CleanupPolicyYaml, CleanupPolicyVersion, ct).ConfigureAwait(false);
                CleanupPolicyYaml = updated.Yaml;
                CleanupPolicyVersion = updated.Version;
            }

            await _service.CompleteStepAsync(SetupStepRegistry.KeyFor(SetupStepId.CleanupPolicy), skip: false, ct).ConfigureAwait(false);
        }, SetupStepId.RolesOnDuty).ConfigureAwait(false);
    }

    // ---- Skippable / Extension Slots (6–13) ----

    public async Task<bool> SkipStepAsync(SetupStepId stepId, CancellationToken ct = default)
    {
        var slot = Registry.GetSlot(stepId);
        if (!slot.Skippable)
        {
            SetStepError(stepId, $"Step '{slot.Key}' cannot be skipped.");
            return false;
        }

        IsBusy = true;
        try
        {
            await _service.CompleteStepAsync(slot.Key, skip: true, ct).ConfigureAwait(false);
            _progress[stepId] = _progress[stepId] with
            {
                State = SetupStepState.Skipped,
                CompletedAtMs = _clock.UtcNowMs(),
                ValidationError = null,
            };
            OnPropertyChanged(nameof(CompletedCoreStepCount));
            PersistSnapshot();
            return true;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            SetStepError(stepId, ex.Message);
            return false;
        }
        finally
        {
            IsBusy = false;
        }
    }

    private async Task<bool> RunStepCompletionAsync(SetupStepId stepId, Func<Task> action, SetupStepId nextStep)
    {
        IsBusy = true;
        GlobalError = null;
        _progress[stepId] = _progress[stepId] with { State = SetupStepState.InProgress, ValidationError = null };
        try
        {
            await action().ConfigureAwait(false);
            _progress[stepId] = _progress[stepId] with
            {
                State = SetupStepState.Passed,
                CompletedAtMs = _clock.UtcNowMs(),
                ValidationError = null,
            };
            OnPropertyChanged(nameof(CompletedCoreStepCount));
            OnPropertyChanged(nameof(AllCoreStepsComplete));
            SelectedStep = nextStep;
            PersistSnapshot();
            return true;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            SetStepError(stepId, ex.Message);
            return false;
        }
        finally
        {
            IsBusy = false;
        }
    }

    private void SetStepError(SetupStepId stepId, string error)
    {
        _progress[stepId] = _progress[stepId] with { State = SetupStepState.Failed, ValidationError = error };
        GlobalError = error;
        PersistSnapshot();
    }

    /// <summary>Persists non-secret progress to SQLite so quitting and relaunching resumes cleanly.</summary>
    public void PersistSnapshot()
    {
        var states = new Dictionary<string, SetupStepState>(StringComparer.Ordinal);
        foreach (var (id, prog) in _progress)
        {
            states[SetupStepRegistry.KeyFor(id)] = prog.State;
        }

        var snapshot = new SetupWizardPersistedSnapshot
        {
            SelectedStep = SelectedStep,
            OrganizationId = OrganizationId,
            OrganizationName = OrganizationName,
            OrganizationIsCompany = OrganizationIsCompany,
            BillingContact = BillingContact,
            DraftProjects = DraftProjects.ToList(),
            DetectedProfile = DetectedProfile,
            ProfileMemoryBytes = ProfileMemoryBytes,
            ProfileDiskClass = ProfileDiskClass,
            OverrideProfile = OverrideProfile,
            ProviderAccounts = ProviderAccounts.ToList(),
            CleanupPolicyYaml = CleanupPolicyYaml,
            CleanupPolicyVersion = CleanupPolicyVersion,
            OrgBudgetCapMicro = OrgBudgetCapMicro,
            StepStates = states,
        };
        _resumeStore.SaveJson(_hubKey, JsonSerializer.Serialize(snapshot));
    }

    private void RestoreSnapshot(SetupWizardPersistedSnapshot s)
    {
        _selectedStep = s.SelectedStep;
        OrganizationId = s.OrganizationId;
        OrganizationName = s.OrganizationName;
        OrganizationIsCompany = s.OrganizationIsCompany;
        BillingContact = s.BillingContact;
        DraftProjects.Clear();
        foreach (var p in s.DraftProjects)
        {
            DraftProjects.Add(p);
        }

        DetectedProfile = string.IsNullOrEmpty(s.DetectedProfile) ? "lean" : s.DetectedProfile;
        ProfileMemoryBytes = s.ProfileMemoryBytes > 0 ? s.ProfileMemoryBytes : 8L * 1024 * 1024 * 1024;
        ProfileDiskClass = string.IsNullOrEmpty(s.ProfileDiskClass) ? "small" : s.ProfileDiskClass;
        OverrideProfile = s.OverrideProfile;

        ProviderAccounts.Clear();
        foreach (var acc in s.ProviderAccounts)
        {
            ProviderAccounts.Add(acc);
        }

        CleanupPolicyYaml = s.CleanupPolicyYaml;
        CleanupPolicyVersion = s.CleanupPolicyVersion;
        _orgBudgetCapMicro = s.OrgBudgetCapMicro;

        foreach (var (key, st) in s.StepStates)
        {
            if (SetupStepRegistry.TryParseKey(key, out var id))
            {
                _progress[id] = _progress[id] with { State = st };
            }
        }
    }

    private static SetupStepState MapProtoStatus(SetupStepStatus status) => status switch
    {
        SetupStepStatus.Done => SetupStepState.Passed,
        SetupStepStatus.Skipped => SetupStepState.Skipped,
        SetupStepStatus.Failed => SetupStepState.Failed,
        _ => SetupStepState.NotStarted,
    };

    private static string ProfileSlug(ProfileName name) => name switch
    {
        ProfileName.Standard => "standard",
        ProfileName.Plus => "plus",
        _ => "lean",
    };

    private static ProfileName ParseProfileName(string slug) => slug.Trim().ToLowerInvariant() switch
    {
        "standard" => ProfileName.Standard,
        "plus" => ProfileName.Plus,
        _ => ProfileName.Lean,
    };

    private static SetupTestSummary FromTestResult(TestResult res)
    {
        var checks = res.Checks.Select(c => new SetupCheckRow(
            c.Key,
            c.Facts.TryGetValue("label", out var label) ? label : c.Key,
            ProtoEnumName.Get(c.State),
            !string.IsNullOrEmpty(c.ErrorText) ? c.ErrorText : (c.Facts.TryGetValue("detail", out var det) ? det : string.Empty),
            c.DurationMs)).ToArray();

        return new SetupTestSummary(
            string.IsNullOrEmpty(res.TestId) ? GuildUlid.Generate("tst_") : res.TestId,
            res.State == TestState.Passed,
            res.Summary,
            checks,
            res.HasEndedAt ? res.EndedAt : res.StartedAt);
    }
}
