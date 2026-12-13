// xUnit tests for P28 SetupWizardStore: steps 1–5 validation & audited completion,
// Test buttons, SQLite quit-and-resume (stripping write-only API keys), pluggable V6 slots 6–13,
// neutral "8 GB baseline" chip, and null = "Unlimited" budget default (WP-151/WP-197).

using GuildHall.Core.Core;
using GuildHall.Core.Data;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.L10n;
using GuildHall.Core.Stores;
using Xunit;

namespace GuildHall.Core.Tests;

public sealed class SetupWizardTests
{
    private sealed class FakeSetupWizardService : ISetupWizardService
    {
        public List<(string Key, bool Skip)> CompletedSteps { get; } = new();
        public List<string> CreatedProjects { get; } = new();
        public string LastSavedApiKey { get; private set; } = string.Empty;

        public Task<GetSetupStateResponse> GetSetupStateAsync(CancellationToken ct = default)
        {
            var resp = new GetSetupStateResponse();
            foreach (var step in Enum.GetValues<SetupStepId>())
            {
                var key = SetupStepRegistry.KeyFor(step);
                var completed = CompletedSteps.FirstOrDefault(x => x.Key == key);
                var status = string.IsNullOrEmpty(completed.Key)
                    ? SetupStepStatus.Todo
                    : (completed.Skip ? SetupStepStatus.Skipped : SetupStepStatus.Done);
                resp.Steps.Add(new SetupStep { Index = (int)step, Key = key, Status = status });
            }

            return Task.FromResult(resp);
        }

        public Task<CompleteStepResponse> CompleteStepAsync(string key, bool skip = false, CancellationToken ct = default)
        {
            CompletedSteps.Add((key, skip));
            return Task.FromResult(new CompleteStepResponse
            {
                Step = new SetupStep { Key = key, Status = skip ? SetupStepStatus.Skipped : SetupStepStatus.Done },
            });
        }

        public Task<IReadOnlyList<Organization>> ListOrganizationsAsync(CancellationToken ct = default)
            => Task.FromResult<IReadOnlyList<Organization>>(Array.Empty<Organization>());

        public Task<Organization> SaveOrganizationAsync(Organization org, long expectedVersion, CancellationToken ct = default)
            => Task.FromResult(new Organization
            {
                Id = string.IsNullOrEmpty(org.Id) ? "org_01" : org.Id,
                Name = org.Name,
                Kind = org.Kind,
                BillingContact = org.BillingContact,
                Version = expectedVersion + 1,
            });

        public Task<Project> CreateProjectAsync(string organizationId, string name, string defaultBackend, CancellationToken ct = default)
        {
            CreatedProjects.Add(name);
            return Task.FromResult(new Project { Id = "prj_" + CreatedProjects.Count, OrganizationId = organizationId, Name = name, DefaultBackend = defaultBackend });
        }

        public Task<GetHubProfileResponse> GetHubProfileAsync(CancellationToken ct = default)
            => Task.FromResult(new GetHubProfileResponse
            {
                Profile = new HubProfile
                {
                    Name = ProfileName.Lean,
                    Detected = ProfileName.Lean,
                    MemoryBytes = 8_589_934_592,
                    DiskClass = "small",
                    DisplayKey = "hub.profile.chip.lean",
                    DisplayName = "8 GB baseline",
                },
            });

        public Task<HubProfile> SetHubProfileAsync(ProfileName name, string reason, CancellationToken ct = default)
            => Task.FromResult(new HubProfile { Name = name, Detected = ProfileName.Lean, MemoryBytes = 8_589_934_592 });

        public Task<IReadOnlyList<ProviderAccount>> ListProviderAccountsAsync(string organizationId, CancellationToken ct = default)
            => Task.FromResult<IReadOnlyList<ProviderAccount>>(Array.Empty<ProviderAccount>());

        public Task<ProviderAccount> SaveProviderAccountAsync(SaveProviderAccountRequest req, CancellationToken ct = default)
        {
            LastSavedApiKey = req.ApiKey;
            return Task.FromResult(new ProviderAccount
            {
                Id = "prv_01",
                OrganizationId = req.OrganizationId,
                Vendor = req.Vendor,
                Mode = req.Mode,
                Label = req.Label,
                SecretSet = !string.IsNullOrEmpty(req.ApiKey),
                Enabled = true,
            });
        }

        public Task<TestResult> TestProviderAccountAsync(string accountId, CancellationToken ct = default)
        {
            var res = new TestResult { TestId = "tst_prov_1", State = TestState.Passed, Summary = "Anthropic API reachable" };
            res.Checks.Add(new TestCheck { Key = "auth", State = CheckState.Pass, DurationMs = 120 });
            return Task.FromResult(res);
        }

        public Task<TestResult> RunToolchainChecksAsync(CancellationToken ct = default)
        {
            var res = new TestResult { TestId = "tst_tc_1", State = TestState.Passed, Summary = "Go 1.26, git, buf verified" };
            res.Checks.Add(new TestCheck { Key = "go", State = CheckState.Pass, DurationMs = 45 });
            return Task.FromResult(res);
        }

        public Task<CleanupPolicy> GetCleanupPolicyAsync(CancellationToken ct = default)
            => Task.FromResult(new CleanupPolicy { Yaml = "thresholds:\n  warn: 75\n", Version = 1 });

        public Task<CleanupPolicy> UpdateCleanupPolicyAsync(string yaml, long expectedVersion, CancellationToken ct = default)
            => Task.FromResult(new CleanupPolicy { Yaml = yaml, Version = expectedVersion + 1 });
    }

    [Fact]
    public async Task SetupWizardStore_CompletesCoreSteps1To5_ResumesFromSqliteWithoutLeakingSecrets_AndSupportsSlots6To13()
    {
        using var cache = GuildCacheStore.CreateInMemory();
        var resume = new SetupResumeStore(cache, new FakeGuildClock(1_797_120_000_000));
        var service = new FakeSetupWizardService();

        var store = new SetupWizardStore("https://hub.example.ts.net", service, resume);
        await store.LoadAndResumeAsync();

        // Registry exposes all 13 canonical slots (5 implemented core + 8 WP-197 slots)
        Assert.Equal(13, store.Registry.OrderedSlots.Count);
        Assert.Equal(5, store.Registry.ImplementedSlots.Count);
        Assert.Equal("lean", store.DetectedProfile);

        // Budgets default to null = Unlimited (zero budget caps/banners by default, R50)
        Assert.False(store.HasAnyBudgetCap);
        Assert.Equal("Unlimited", store.FormatBudgetValue(GuildLocale.En));
        Assert.Equal("不限", store.FormatBudgetValue(GuildLocale.ZhHans));

        // Step 1: Validation rejects blank org name
        Assert.False(await store.CompleteStep1OrganizationAsync(GuildLocale.En));
        store.OrganizationName = "Example Studio";
        store.AddDraftProject("Guild Hall");
        Assert.True(await store.CompleteStep1OrganizationAsync(GuildLocale.En));
        Assert.Equal(SetupStepId.HubProfile, store.SelectedStep);

        // Step 2: Hub profile
        Assert.True(await store.CompleteStep2HubProfileAsync());
        Assert.Equal(SetupStepId.ProviderAccounts, store.SelectedStep);

        // Step 3: Provider account (write-only API key wiped from memory & NEVER persisted to SQLite!)
        store.NewProviderVendor = "anthropic";
        store.NewProviderLabel = "Team Anthropic";
        store.NewProviderApiKey = "sk-ant-super-secret-value";
        store.NewProviderTermsConfirmed = true;
        var savedAcc = await store.AddAndSaveProviderAccountAsync();
        Assert.NotNull(savedAcc);
        Assert.Equal(string.Empty, store.NewProviderApiKey);

        var persistedRaw = resume.LoadJson("https://hub.example.ts.net");
        Assert.NotNull(persistedRaw);
        Assert.DoesNotContain("sk-ant-super-secret-value", persistedRaw!, StringComparison.Ordinal);

        var provTest = await store.TestProviderAccountAsync(savedAcc!.Id);
        Assert.NotNull(provTest);
        Assert.True(provTest!.Passed);
        Assert.True(await store.CompleteStep3ProvidersAsync(GuildLocale.En));

        // Simulate quit-and-resume on a brand-new SetupWizardStore instance backed by the same SQLite DB!
        var resumedStore = new SetupWizardStore("https://hub.example.ts.net", service, resume);
        await resumedStore.LoadAndResumeAsync();
        Assert.True(resumedStore.DidResumeFromDisk);
        Assert.Equal(SetupStepId.Toolchains, resumedStore.SelectedStep);
        Assert.Equal(SetupStepId.Toolchains, resumedStore.ResumedAtStep);
        Assert.Equal("Example Studio", resumedStore.OrganizationName);
        Assert.Equal(3, resumedStore.CompletedCoreStepCount);

        // Step 4: Toolchains test & complete
        Assert.True(await resumedStore.CompleteStep4ToolchainsAsync());
        Assert.Equal(SetupStepId.CleanupPolicy, resumedStore.SelectedStep);

        // Step 5: Clean-up policy complete
        Assert.True(await resumedStore.CompleteStep5CleanupAsync());
        Assert.True(resumedStore.AllCoreStepsComplete);

        // Extension slot 13 (Budgets) can be skipped cleanly with "Set up later"
        Assert.True(await resumedStore.SkipStepAsync(SetupStepId.Budgets));
        Assert.Equal(SetupStepState.Skipped, resumedStore.GetProgress(SetupStepId.Budgets).State);
    }
}
