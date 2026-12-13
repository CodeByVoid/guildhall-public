// Comprehensive cross-platform xUnit tests for WP-152, WP-153, WP-154, and WP-155 Windows workspace ViewModels:
// - WP-152: P02 Home (live My jobs strip, dynamic 22:00-02:00 window banner, D2 privacy, unread badge),
//           P03 Projects, P04 Project overview (nullable Unlimited budget), P06 New thread (shared/private + D2 notice).
// - WP-153: P05 Thread (coalesced streaming, shared queue Edit/Withdraw/Steer/Stop, merge_same_sender,
//           8 GB lean memory/pressure banners, dynamic heavy-job wait, node_required, VirtualizedLogBuffer,
//           artifact chips, D2 private indicator, offline FIFO outbox, interrupted side-effect resolution).
// - WP-154: P07 Run detail (cloud: <runner> route labels, Windows "Unsigned" / "Test-signed, internal only" badges,
//           test summary, zero Approve on held release), P08 Build workspace (30-job live queue sync, unified diff,
//           audited Terminal Takeover under branch lock with lock_held refusal), P12 Runs history (filters, pagination,
//           Cancel own jobs).
// - WP-155: P09 Inbox (read-only Feishu approvals, release sign-off, ownership transfer 24h countdown, R30 non-self
//           two-person check), P16 Search (D2 private-thread isolation, keyboard nav), P22 Board (drag/move with
//           expected_version, amber "Changed in Feishu, review", optimistic version_conflict + Feishu SYNC_STATE_CONFLICT
//           side-by-side resolution), P29 Backlog item (structured Base custom fields), P30 Notifications (Focus Hold
//           with P0/critical bypass + Windows local bridge + preferences).
// - Cross-cutting bilingual en / zh-Hans audit (zero zh-CN, zero hardcoded 01:00/05:00, zero Approve button labels).

using System.Collections.Immutable;
using GuildHall.Core.Core;
using GuildHall.Core.Data;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.L10n;
using GuildHall.Core.Net;
using GuildHall.Core.State.Reducers;
using GuildHall.Core.Stores;
using GuildHall.Core.ViewModels.Workspace;
using Xunit;
using ProtoBuildJob = GuildHall.Core.Gen.V1.BuildJob;
using ProtoMember = GuildHall.Core.Gen.V1.Member;
using ProtoRoute = GuildHall.Core.Gen.V1.Route;
using ThreadState = GuildHall.Core.State.Reducers.ThreadState;

namespace GuildHall.Core.Tests;

public sealed class WorkspacePagesTests
{
    private const long BaseTimeMs = 1_797_120_000_000L;

    private static (FakeGuildClock Clock, HubStatusStore HubStatus, FakeWorkspaceRpcClient Rpc) CreateFixture(
        string callerId = "mem_alice",
        bool isAdmin = false)
    {
        var clock = new FakeGuildClock(BaseTimeMs);
        var serverClock = new ServerOffsetClock(clock);
        var hubStatus = new HubStatusStore(serverClock, GuildL10n.Shared) { IsAdmin = isAdmin };
        hubStatus.UpdateConnectionState(new StreamConnectionState(StreamConnectionStatus.Connected));
        var rpc = new FakeWorkspaceRpcClient(clock, callerMemberId: callerId);
        return (clock, hubStatus, rpc);
    }

    private static MemberRecord MakeMember(string id, string name, bool isOwner = false, params string[] roles)
        => new()
        {
            Id = id,
            Name = name,
            IsOwner = isOwner,
            Roles = roles.Select(static r => new RoleGrantRecord { Role = r }).ToImmutableArray(),
        };

    private static void PushCustomWindow(
        HubStatusStore store,
        string start = "22:00",
        string end = "02:00",
        bool active = false,
        long? nextStartAt = null,
        long? nextEndAt = null,
        bool memoryPressure = false,
        bool affectsMeWindow = true)
    {
        var status = new HubStatus
        {
            SentAt = BaseTimeMs,
            Profile = new HubProfile
            {
                Name = ProfileName.Lean,
                Detected = ProfileName.Lean,
                MemoryBytes = 8_589_934_592L,
                DiskClass = "small",
                DisplayKey = "hub.profile.chip.lean",
                DisplayName = "8 GB baseline",
            },
            Window = new WindowStatus
            {
                Enabled = true,
                Effective = true,
                Active = active,
                Start = start,
                End = end,
                NextStartAt = nextStartAt ?? (BaseTimeMs + (25 * 60_000L)),
                NextEndAt = nextEndAt ?? (BaseTimeMs + (265 * 60_000L)),
            },
        };
        if (affectsMeWindow)
        {
            status.AffectsMe.Add(DegradedKind.WindowActive);
        }
        if (memoryPressure)
        {
            status.Degraded.Add(new DegradedReason
            {
                Kind = DegradedKind.MemoryPressure,
                Since = BaseTimeMs,
                ExpectedDurationS = 90,
            });
        }

        store.ApplyServerFrame(new ServerFrame { HubStatus = status });
    }

    // ========================================================================
    // WP-152: P02 Home, P03 Projects, P04 Project Overview, P06 New Thread
    // ========================================================================

    [Fact]
    public async Task P02_HomeViewModel_LiveMyJobsStrip_DynamicWindow2200To0200_AndD2PrivateIsolation()
    {
        var (clock, hubStatus, rpc) = CreateFixture("mem_alice");
        PushCustomWindow(hubStatus, start: "22:00", end: "02:00", active: false, nextStartAt: BaseTimeMs + (20 * 60_000L));

        var alice = MakeMember("mem_alice", "Alice", roles: "ROLE_DEVELOPER");
        rpc.Projects.Add(new ProjectRecord { Id = "prj_win", Name = "Windows Client", Stage = "active", DefaultBackend = "codex" });
        rpc.Threads.Add(new ThreadRecord
        {
            Id = "thr_shared",
            ProjectId = "prj_win",
            Title = "Shared WinUI sprint",
            Visibility = ProtoEnumName.Get(ThreadVisibility.Shared),
            CreatorId = "mem_bob",
            UpdatedAt = BaseTimeMs + 100,
        });
        rpc.Threads.Add(new ThreadRecord
        {
            Id = "thr_alice_priv",
            ProjectId = "prj_win",
            Title = "Alice private scratch",
            Visibility = ProtoEnumName.Get(ThreadVisibility.Private),
            CreatorId = "mem_alice",
            UpdatedAt = BaseTimeMs + 200,
        });
        rpc.Threads.Add(new ThreadRecord
        {
            Id = "thr_bob_priv",
            ProjectId = "prj_win",
            Title = "Bob secret notes",
            Visibility = ProtoEnumName.Get(ThreadVisibility.Private),
            CreatorId = "mem_bob",
            UpdatedAt = BaseTimeMs + 300,
        });

        var vm = new HomeViewModel(rpc, hubStatus, clock, TimeZoneInfo.Utc) { CurrentMember = alice };
        await vm.RefreshAsync();

        // Dynamic 22:00-02:00 window banner (never hardcoded 01:00/05:00)
        var enBanner = vm.GetWindowBanner(GuildLocale.En, BaseTimeMs);
        var zhBanner = vm.GetWindowBanner(GuildLocale.ZhHans, BaseTimeMs);
        Assert.NotNull(enBanner);
        Assert.NotNull(zhBanner);
        Assert.Contains("22:00", enBanner!.HeadlineText, StringComparison.Ordinal);
        Assert.Contains("22:00", enBanner.ScheduleRangeText!, StringComparison.Ordinal);
        Assert.Contains("02:00", enBanner.ScheduleRangeText!, StringComparison.Ordinal);
        Assert.DoesNotContain("01:00", enBanner.HeadlineText, StringComparison.Ordinal);
        Assert.DoesNotContain("05:00", enBanner.ScheduleRangeText!, StringComparison.Ordinal);
        Assert.Contains("22:00", zhBanner!.ScheduleRangeText!, StringComparison.Ordinal);

        // Live stream update on `me` & `buildq` updates unread badge and "My jobs" strip
        var meSnap = new MeSnapshot
        {
            Member = new ProtoMember { Id = "mem_alice", Name = "Alice" },
            Unread = 4,
        };
        vm.ApplyServerFrame(new ServerFrame { Snapshot = new Snapshot { Topic = "me", Seq = 1, Me = meSnap } });
        Assert.Equal(4, vm.UnreadNotificationCount);

        var buildqSnap = new BuildqSnapshot();
        buildqSnap.Jobs.Add(new ProtoBuildJob
        {
            Id = "job_cloud_1",
            ProjectId = "prj_win",
            InitiatorId = "mem_alice",
            Title = "Package Windows MSIX",
            Kind = JobKind.Windows,
            State = JobState.Queued,
            Position = 2,
            Route = new ProtoRoute { Kind = RouteKind.Cloud, CloudRunnerName = "github-windows" },
            EtaAt = BaseTimeMs + 180_000L,
            EnqueuedAt = BaseTimeMs,
        });
        buildqSnap.Jobs.Add(new ProtoBuildJob
        {
            Id = "job_heavy_2",
            ProjectId = "prj_win",
            InitiatorId = "mem_alice",
            Title = "Unity full release",
            Kind = JobKind.Compile,
            State = JobState.Queued,
            Position = 3,
            ResourceClass = ResourceClass.Heavy,
            Route = new ProtoRoute { Kind = RouteKind.Window },
            WaitingReason = "heavy_window",
            EnqueuedAt = BaseTimeMs + 10,
        });
        vm.ApplyServerFrame(new ServerFrame { Snapshot = new Snapshot { Topic = "buildq", Seq = 1, Buildq = buildqSnap } });

        var myJobs = vm.GetMyJobRows(GuildLocale.En, BaseTimeMs);
        Assert.Equal(2, myJobs.Count);
        Assert.Equal("job_cloud_1", myJobs[0].Id);
        Assert.Equal("#2", myJobs[0].PositionBadge);
        Assert.Equal("cloud: github-windows", myJobs[0].RouteLabel);
        Assert.NotNull(myJobs[0].EtaText);
        Assert.Contains("starts about", myJobs[0].EtaText!, StringComparison.Ordinal);

        Assert.Equal("job_heavy_2", myJobs[1].Id);
        Assert.Contains("22:00", myJobs[1].RouteLabel, StringComparison.Ordinal);
        Assert.DoesNotContain("01:00", myJobs[1].RouteLabel, StringComparison.Ordinal);
        Assert.DoesNotContain("starts about", myJobs[1].EtaText ?? string.Empty, StringComparison.Ordinal); // Clock ETA omitted when EtaAt is null (R48)

        // Strict D2 private thread isolation: Bob's private thread NEVER appears
        var allVisible = vm.GetFilteredActiveThreads();
        Assert.Equal(2, allVisible.Count);
        Assert.DoesNotContain(allVisible, t => t.Id == "thr_bob_priv");

        vm.ThreadFilter = HomeThreadFilter.MyPrivate;
        var privOnly = vm.GetFilteredActiveThreads();
        Assert.Single(privOnly);
        Assert.Equal("thr_alice_priv", privOnly[0].Id);
    }

    [Fact]
    public async Task P03_P04_ProjectsAndProjectOverview_FilterCreateAndNullableUnlimitedBudget()
    {
        var (clock, hubStatus, rpc) = CreateFixture("mem_lead");
        rpc.Projects.Add(new ProjectRecord { Id = "prj_1", Name = "Alpha", Stage = "active", DefaultBackend = "claude_code" });
        rpc.Projects.Add(new ProjectRecord { Id = "prj_arch", Name = "Legacy", Stage = "archived", DefaultBackend = "hermes" });

        var projectsVm = new ProjectsViewModel(rpc);
        await projectsVm.LoadAsync();
        Assert.Single(projectsVm.FilteredProjects);

        projectsVm.IncludeArchived = true;
        await projectsVm.LoadAsync();
        Assert.Equal(2, projectsVm.FilteredProjects.Count);

        // Validation on empty name
        projectsVm.NewProjectName = "   ";
        Assert.Null(await projectsVm.CreateProjectAsync(GuildLocale.En));
        Assert.False(string.IsNullOrEmpty(projectsVm.ValidationError));

        // Successful creation
        projectsVm.NewProjectName = "Guild Windows";
        projectsVm.NewProjectBackend = "codex";
        var created = await projectsVm.CreateProjectAsync(GuildLocale.En);
        Assert.NotNull(created);
        Assert.Equal("Guild Windows", created!.Name);

        // P04 Project Overview with nullable Unlimited budget (R50)
        rpc.Overviews[created.Id] = new ProjectOverviewRecord(
            Project: created,
            OpenThreads: 5,
            RunningTurns: 2,
            QueuedJobs: 3,
            OpenBacklogItems: 11,
            MissingDocuments: 0,
            RecentThreadIds: ImmutableArray<string>.Empty,
            SpendMicro: 12_500_000L,
            CapMicro: null,
            Members: ImmutableArray.Create(new ProjectMemberSummary("mem_lead", "Lin", "", ImmutableArray.Create("ROLE_LEAD"))));

        var overviewVm = new ProjectOverviewViewModel(created.Id, rpc, hubStatus, clock, TimeZoneInfo.Utc);
        await overviewVm.LoadAsync();

        Assert.NotNull(overviewVm.Overview);
        Assert.Equal(5, overviewVm.Overview!.OpenThreads);
        Assert.Equal(11, overviewVm.Overview.OpenBacklogItems);
        Assert.False(overviewVm.HasBudgetCap);
        Assert.Contains("Unlimited", overviewVm.FormatBudgetSummary(GuildLocale.En), StringComparison.Ordinal);
        Assert.Contains("不限", overviewVm.FormatBudgetSummary(GuildLocale.ZhHans), StringComparison.Ordinal);
    }

    [Fact]
    public async Task P06_NewThreadViewModel_SharedRequiresProject_PrivateShowsD2Notice_AndNullableBudget()
    {
        var (_, _, rpc) = CreateFixture("mem_alice");
        rpc.Projects.Add(new ProjectRecord { Id = "prj_1", Name = "Guild Hall", DefaultBackend = "claude_code" });

        var vm = new NewThreadViewModel(rpc);
        await vm.LoadProjectsAsync();

        // Shared without project is rejected
        vm.Visibility = NewThreadVisibilityChoice.Shared;
        vm.SelectedProjectId = string.Empty;
        vm.Title = "Missing project shared thread";
        Assert.Null(await vm.SubmitAsync(GuildLocale.En));
        Assert.False(string.IsNullOrEmpty(vm.ValidationError));
        Assert.False(vm.IsPrivateNoticeVisible);

        // Private shows bilingual D2 notice and permits scratch thread without project
        vm.Visibility = NewThreadVisibilityChoice.Private;
        Assert.True(vm.IsPrivateNoticeVisible);
        Assert.Contains("D2", vm.GetPrivateNoticeTitle(GuildLocale.En), StringComparison.Ordinal);
        Assert.Contains("D2", vm.GetPrivateNoticeTitle(GuildLocale.ZhHans), StringComparison.Ordinal);
        Assert.Contains("TV wall", vm.GetPrivateNoticeBody(GuildLocale.En), StringComparison.Ordinal);
        Assert.Contains("电视墙", vm.GetPrivateNoticeBody(GuildLocale.ZhHans), StringComparison.Ordinal);

        vm.SelectedProjectId = string.Empty;
        vm.Title = "Private debugging scratch";
        vm.BudgetDollarsText = string.Empty; // Blank = Unlimited (R50)
        var privateThread = await vm.SubmitAsync(GuildLocale.En);
        Assert.NotNull(privateThread);
        Assert.Equal(ProtoEnumName.Get(ThreadVisibility.Private), privateThread!.Visibility);
        Assert.Empty(rpc.RecordedBudgetSaves); // Never calls SaveBudget when blank

        // Explicit budget cap calls SaveThreadBudgetAsync
        vm.Visibility = NewThreadVisibilityChoice.Shared;
        vm.SelectedProjectId = "prj_1";
        vm.Title = "Capped feature thread";
        vm.BudgetDollarsText = "25.50";
        var capped = await vm.SubmitAsync(GuildLocale.En);
        Assert.NotNull(capped);
        Assert.Single(rpc.RecordedBudgetSaves);
        Assert.Equal(25_500_000L, rpc.RecordedBudgetSaves[0].CapMicro);
    }

    // ========================================================================
    // WP-153: P05 Thread Live Shared Session
    // ========================================================================

    [Fact]
    public async Task P05_ThreadViewModel_CoalescedStreaming_MergeSameSender_QueueEditWithdrawSteerStop()
    {
        var (clock, hubStatus, rpc) = CreateFixture("mem_alice");
        var alice = MakeMember("mem_alice", "Alice", roles: "ROLE_DEVELOPER");
        var threadId = "thr_live_1";
        rpc.Threads.Add(new ThreadRecord
        {
            Id = threadId,
            ProjectId = "prj_1",
            Title = "WinUI Thread",
            Visibility = ProtoEnumName.Get(ThreadVisibility.Shared),
            CreatorId = "mem_alice",
        });

        using var vm = new ThreadViewModel(threadId, rpc, hubStatus, clock: clock, timeZone: TimeZoneInfo.Utc)
        {
            CurrentMember = alice,
            Locale = GuildLocale.En,
        };
        await vm.LoadAsync();

        // Seed snapshot with an active turn so streaming deltas & steer/stop work
        vm.PublishThreadStateImmediate(new ThreadState
        {
            Topic = $"thread:{threadId}",
            Thread = rpc.Threads[0],
            LastSeq = 1,
            RunningTurn = new TurnRecord
            {
                Id = "trn_1",
                ThreadId = threadId,
                State = ProtoEnumName.Get(TurnState.Running),
                Backend = "codex",
            },
        });

        // Burst 20 streaming text deltas -> coalesced into a single UI publish
        var publishBefore = vm.UiPublishCount;
        for (var i = 0; i < 20; i++)
        {
            vm.IngestStreamFrame(new ServerFrame
            {
                Event = new Event
                {
                    Topic = $"thread:{threadId}",
                    Seq = 2 + i,
                    Type = "agent.text.delta",
                    AgentTextDelta = new AgentText { TurnId = "trn_1", ItemId = "itm_1", Text = $"tok{i} " },
                },
            });
        }

        vm.FlushCoalescedUpdates();
        Assert.Equal(20, vm.CoalescedFrameCount);
        Assert.True(vm.UiPublishCount - publishBefore < 20);
        Assert.Contains(vm.TimelineItems, it => it.Kind == ThreadTimelineItemKind.StreamingText && it.BodyText.Contains("tok19", StringComparison.Ordinal));

        // Shared message queue: send two consecutive queued messages from Alice + one from Bob
        vm.ComposerMode = ThreadComposerMode.Queue;
        vm.ComposerText = "First prompt from Alice";
        Assert.True(await vm.SendComposerMessageAsync());
        vm.ComposerText = "Second prompt from Alice";
        Assert.True(await vm.SendComposerMessageAsync());

        // Add Bob's queued message to verify merge_same_sender groups Alice's two while keeping Bob separate
        var queuedState = ProtoEnumName.Get(MessageState.Queued);
        var bobMsg = new MessageRecord
        {
            Id = "msg_bob_q",
            ThreadId = threadId,
            Seq = 99,
            SenderId = "mem_bob",
            Kind = ProtoEnumName.Get(MessageKind.Prompt),
            Mode = ProtoEnumName.Get(MessageMode.Queue),
            State = queuedState,
            Text = "Prompt from Bob",
            CreatedAt = BaseTimeMs + 50,
        };
        vm.PublishThreadStateImmediate(vm.ThreadState with
        {
            Messages = vm.ThreadState.Messages.Add(bobMsg),
            Queued = vm.ThreadState.Queued.Add(bobMsg),
        });

        // merge_same_sender = true: Alice's 2 consecutive prompts share MergeGroupSize=2 while Bob stays separate
        vm.MergeSameSenderEnabled = true;
        var mergedRows = vm.QueuedRows;
        Assert.Equal(3, mergedRows.Count);
        Assert.Equal(2, mergedRows[0].MergeGroupSize);
        Assert.False(mergedRows[0].MergesWithPrevious);
        Assert.Equal(2, mergedRows[1].MergeGroupSize);
        Assert.True(mergedRows[1].MergesWithPrevious);
        Assert.Contains("First prompt from Alice", mergedRows[0].Text, StringComparison.Ordinal);
        Assert.Contains("Second prompt from Alice", mergedRows[1].Text, StringComparison.Ordinal);
        Assert.Equal(1, mergedRows[2].MergeGroupSize);
        Assert.False(mergedRows[2].MergesWithPrevious);
        Assert.Equal("mem_bob", mergedRows[2].SenderId);

        // merge_same_sender = false: 3 unmerged rows (each MergeGroupSize=1)
        vm.MergeSameSenderEnabled = false;
        Assert.Equal(3, vm.QueuedRows.Count);
        Assert.All(vm.QueuedRows, r => { Assert.Equal(1, r.MergeGroupSize); Assert.False(r.MergesWithPrevious); });

        // Edit & Withdraw Alice's queued message
        var firstAliceMsgId = vm.QueuedRows[0].MessageId;
        vm.BeginEditQueuedMessage(firstAliceMsgId);
        vm.EditingQueuedMessageText = "Edited prompt from Alice";
        Assert.True(await vm.SaveEditedQueuedMessageAsync());
        Assert.Single(rpc.RecordedEdits);
        Assert.Equal("Edited prompt from Alice", rpc.RecordedEdits[0].Text);

        Assert.True(await vm.WithdrawQueuedMessageAsync(firstAliceMsgId));
        Assert.Contains(firstAliceMsgId, rpc.RecordedWithdrawals);

        // Steer running turn & Stop running turn
        vm.ComposerMode = ThreadComposerMode.Steer;
        vm.ComposerText = "Focus only on GuildHall.Core";
        Assert.True(await vm.SendComposerMessageAsync());
        Assert.Equal(MessageMode.Steer, rpc.RecordedSendMessages[^1].Mode);

        Assert.True(await vm.StopRunningTurnAsync());
        Assert.Single(rpc.RecordedStopTurns);
        Assert.Equal("trn_1", rpc.RecordedStopTurns[0].TurnId);
    }

    [Fact]
    public async Task P05_ThreadViewModel_Lean8GbMemoryPressure_DynamicHeavyWindow_Artifacts_LogBuffer_AndOfflineOutbox()
    {
        var (clock, hubStatus, rpc) = CreateFixture("mem_alice");
        PushCustomWindow(hubStatus, start: "22:00", end: "02:00", active: false, nextStartAt: BaseTimeMs + (15 * 60_000L), memoryPressure: true);

        using var cache = new GuildCacheStore(":memory:");
        var outbox = new GuildOutboxStore(cache);
        var threadId = "thr_priv_8gb";

        using var vm = new ThreadViewModel(threadId, rpc, hubStatus, cache, outbox, clock, TimeZoneInfo.Utc)
        {
            CurrentMember = MakeMember("mem_alice", "Alice", roles: "ROLE_DEVELOPER"),
        };

        var heavyJob = new BuildJobRecord
        {
            Id = "job_heavy_win",
            ThreadId = threadId,
            Title = "Windows Installer",
            State = ProtoEnumName.Get(JobState.Queued),
            ResourceClass = ProtoEnumName.Get(ResourceClass.Heavy),
            WaitingReason = "heavy_window",
            Route = new RouteState { Kind = ProtoEnumName.Get(RouteKind.Window) },
            NodeRequired = true,
            Artifacts = ImmutableArray.Create(new ArtifactState
            {
                Name = "GuildHall-x64.msix",
                SizeBytes = 52_428_800L, // 50 MiB
                Sha256 = "abcdef0123456789fedcba",
                RetentionClass = "release",
            }),
        };

        var uncertainSe = new SideEffectRecord
        {
            Id = "se_1",
            ThreadId = threadId,
            Kind = "github.push",
            Target = "origin/main",
            State = ProtoEnumName.Get(SideEffectState.Uncertain),
        };
        rpc.SideEffects["se_1"] = uncertainSe;

        vm.PublishThreadStateImmediate(new ThreadState
        {
            Topic = $"thread:{threadId}",
            Thread = new ThreadRecord
            {
                Id = threadId,
                Title = "Private 8 GB Test",
                Visibility = ProtoEnumName.Get(ThreadVisibility.Private),
                Status = ProtoEnumName.Get(ThreadStatus.Interrupted),
                CreatorId = "mem_alice",
            },
            Jobs = ImmutableArray.Create(heavyJob),
            SideEffects = ImmutableArray.Create(uncertainSe),
        });

        // D2 private indicator
        Assert.True(vm.IsPrivateThread);

        // 8 GB lean profile chip & memory pressure banner (en & zh-Hans)
        var (enChip, chipTone) = vm.GetProfileChip(GuildLocale.En);
        var (zhChip, _) = vm.GetProfileChip(GuildLocale.ZhHans);
        Assert.Equal("8 GB baseline", enChip);
        Assert.Equal("8 GB 基准", zhChip);
        Assert.Equal(StatusChipTone.Neutral, chipTone);

        var (memVis, memTitleEn, _, _) = vm.GetMemoryPressureBanner(GuildLocale.En);
        var (_, memTitleZh, _, _) = vm.GetMemoryPressureBanner(GuildLocale.ZhHans);
        Assert.True(memVis);
        Assert.Contains("8 GB", memTitleEn, StringComparison.Ordinal);
        Assert.Contains("8 GB", memTitleZh, StringComparison.Ordinal);

        // Dynamic heavy-job wait banner (22:00, never hardcoded 01:00/05:00) + node_required
        var heavyBanner = vm.GetHeavyWindowWaitBanner(GuildLocale.En, BaseTimeMs);
        Assert.NotNull(heavyBanner);
        Assert.Contains("22:00", heavyBanner!, StringComparison.Ordinal);
        Assert.DoesNotContain("01:00", heavyBanner, StringComparison.Ordinal);
        Assert.True(vm.HasNodeRequiredJob);

        // Artifact chip with binary MiB size
        Assert.Single(vm.Artifacts);
        Assert.Equal("GuildHall-x64.msix", vm.Artifacts[0].Name);
        Assert.Contains("50", vm.Artifacts[0].FormattedSize, StringComparison.Ordinal);
        Assert.Contains("MiB", vm.Artifacts[0].FormattedSize, StringComparison.Ordinal);

        // VirtualizedLogBuffer bounded eviction
        for (var i = 0; i < 100; i++) vm.LogBuffer.AppendLine($"build line {i}");
        Assert.Equal(100, vm.LogBuffer.Count);
        Assert.Equal("build line 99", vm.LogBuffer.Tail(1)[0]);

        // Offline FIFO outbox queueing & flush on reconnect
        await vm.SetOfflineAndFlushIfReconnectedAsync(offline: true);
        vm.ComposerText = "Offline message 1";
        Assert.True(await vm.SendComposerMessageAsync());
        vm.ComposerText = "Offline message 2";
        Assert.True(await vm.SendComposerMessageAsync());
        Assert.Equal(2, vm.PendingOutbox.Length);
        Assert.Empty(rpc.RecordedSendMessages);

        var flush = await vm.SetOfflineAndFlushIfReconnectedAsync(offline: false);
        Assert.NotNull(flush);
        Assert.Equal(2, flush!.DeliveredCount);
        Assert.Empty(vm.PendingOutbox);
        Assert.Equal(2, rpc.RecordedSendMessages.Count);
        Assert.Equal("Offline message 1", rpc.RecordedSendMessages[0].Text);
        Assert.Equal("Offline message 2", rpc.RecordedSendMessages[1].Text);

        // Interrupted turn uncertain side-effect resolution
        Assert.True(vm.IsInterrupted);
        Assert.Equal(1, vm.InterruptedSummary.UnresolvedCount);
        var resolved = await vm.ResolveSideEffectAsync("se_1", SideEffectAction.CheckedDone);
        Assert.NotNull(resolved);
        Assert.Equal(ProtoEnumName.Get(SideEffectState.Confirmed), resolved!.State);
    }

    // ========================================================================
    // WP-154: P07 Run Detail, P08 Build Workspace, P12 Runs History
    // ========================================================================

    [Fact]
    public void P07_RunDetailViewModel_CloudRouteLabels_WindowsSigningBadges_TestSummary_AndZeroApprove()
    {
        var (clock, hubStatus, rpc) = CreateFixture("mem_dev");
        var vm = new RunDetailViewModel("run_win_1", rpc, hubStatus, clock, TimeZoneInfo.Utc)
        {
            CurrentMember = MakeMember("mem_dev", "Dev", roles: "ROLE_DEVELOPER"),
        };

        vm.SeedData(
            run: new RunRecord(
                Id: "run_win_1",
                ProjectId: "prj_win",
                ThreadId: "thr_1",
                Kind: ProtoEnumName.Get(RunKind.Turn),
                RefId: "trn_1",
                State: "completed",
                Summary: "42 passed, 1 failed, 2 skipped",
                InitiatorId: "mem_dev",
                StartedAt: BaseTimeMs,
                EndedAt: BaseTimeMs + 95_000L,
                CostMicro: 3_250_000L,
                Turn: new TurnRecord { Id = "trn_1", Backend = "codex", Model = "gpt-5", Profile = "default" }),
            jobs: new[]
            {
                new BuildJobRecord
                {
                    Id = "job_unsigned",
                    Title = "Windows unsigned dev MSIX",
                    Kind = ProtoEnumName.Get(JobKind.Windows),
                    State = ProtoEnumName.Get(JobState.Succeeded),
                    RanOn = "cloud:github-windows",
                    Route = new RouteState { Kind = ProtoEnumName.Get(RouteKind.Cloud), CloudRunnerName = "github-windows" },
                    SignedWith = new SignedWithState { AppKey = "guildhall-win", Method = "none" },
                    ExitCode = 0,
                    EnqueuedAt = BaseTimeMs,
                    StartedAt = BaseTimeMs,
                    EndedAt = BaseTimeMs + 60_000L,
                },
                new BuildJobRecord
                {
                    Id = "job_testsigned",
                    Title = "Windows internal sideload MSIX",
                    Kind = ProtoEnumName.Get(JobKind.Windows),
                    State = ProtoEnumName.Get(JobState.Held),
                    RanOn = "node:win-builder-01",
                    NodeName = "win-builder-01",
                    SignedWith = new SignedWithState
                    {
                        AppKey = "guildhall-win",
                        Method = "self_signed_test",
                        DevinfoCommit = "9a8b7c6d5e4f",
                    },
                    EnqueuedAt = BaseTimeMs + 10,
                },
                new BuildJobRecord
                {
                    Id = "job_localpfx",
                    Title = "Windows EV local_pfx MSIX",
                    Kind = ProtoEnumName.Get(JobKind.Windows),
                    State = ProtoEnumName.Get(JobState.Succeeded),
                    RanOn = "hub",
                    SignedWith = new SignedWithState
                    {
                        AppKey = "guildhall-win",
                        Method = "local_pfx",
                        DevinfoCommit = "1234567890ab",
                    },
                    EnqueuedAt = BaseTimeMs + 20,
                },
            });

        // Test summary parsing
        Assert.NotNull(vm.TestSummary);
        Assert.Equal(42, vm.TestSummary!.Passed);
        Assert.Equal(1, vm.TestSummary.Failed);
        Assert.Equal(2, vm.TestSummary.Skipped);

        var enRows = vm.GetJobRows(GuildLocale.En, BaseTimeMs + 100_000L);
        var zhRows = vm.GetJobRows(GuildLocale.ZhHans, BaseTimeMs + 100_000L);
        Assert.Equal(3, enRows.Count);

        // 1. cloud: <runner> + Windows "Unsigned" / "未签名"
        Assert.Equal("cloud: github-windows", enRows[0].RanOnLabel);
        Assert.Equal("Unsigned", enRows[0].Signing.WindowsProviderLabel);
        Assert.Equal("未签名", zhRows[0].Signing.WindowsProviderLabel);
        Assert.False(string.IsNullOrEmpty(enRows[0].Signing.SmartScreenNote));

        // 2. node: <name> + Windows "Test-signed, internal only" + Signed with + Held release ZERO Approve
        Assert.Equal("node: win-builder-01", enRows[1].RanOnLabel);
        Assert.Equal("Test-signed, internal only", enRows[1].Signing.WindowsProviderLabel);
        Assert.Equal("测试签名，仅限内部使用", zhRows[1].Signing.WindowsProviderLabel);
        Assert.Contains("9a8b7c6", enRows[1].Signing.SignedWithLine!, StringComparison.Ordinal);
        Assert.True(enRows[1].IsHeldRelease);
        var actionLabelsEn = vm.GetActionButtonTitles(enRows[1], GuildLocale.En);
        var actionLabelsZh = vm.GetActionButtonTitles(zhRows[1], GuildLocale.ZhHans);
        Assert.Contains("Open in Feishu", actionLabelsEn);
        Assert.Contains("在飞书中打开", actionLabelsZh);
        Assert.DoesNotContain(actionLabelsEn, s => s.Contains("Approve", StringComparison.OrdinalIgnoreCase));
        Assert.DoesNotContain(actionLabelsZh, s => s.Contains("批准", StringComparison.Ordinal));

        // 3. local_pfx omits the unsigned/test-signed warning badge
        Assert.Equal("hub", enRows[2].RanOnLabel);
        Assert.Null(enRows[2].Signing.WindowsProviderLabel);
        Assert.Contains("1234567", enRows[2].Signing.SignedWithLine!, StringComparison.Ordinal);
    }

    [Fact]
    public async Task P08_BuildWorkspaceViewModel_Live30JobQueueSync_UnifiedDiff_AndBranchLockTakeover()
    {
        var (clock, hubStatus, rpc) = CreateFixture("mem_dev");
        PushCustomWindow(hubStatus, start: "22:00", end: "02:00", active: false, nextStartAt: BaseTimeMs + (40 * 60_000L));

        var vm = new BuildWorkspaceViewModel(rpc, hubStatus, clock: clock, timeZone: TimeZoneInfo.Utc);
        vm.SeedContext(
            projects: new[] { new ProjectRecord { Id = "prj_1", Name = "Core" } },
            files: new[]
            {
                new WorkspaceFileEntry(
                    "windows/src/App.cs",
                    WorkspaceFileChangeKind.Modified,
                    1,
                    1,
                    "--- a/windows/src/App.cs\n+++ b/windows/src/App.cs\n@@ -10,2 +10,2 @@\n-old();\n+new();\n context();"),
            });

        // Push 30 live jobs via buildq snapshot (1 running + 29 queued #1..#29)
        var snap = new BuildqSnapshot();
        snap.Jobs.Add(new ProtoBuildJob
        {
            Id = "job_run_00",
            ProjectId = "prj_1",
            Title = "Running hub job",
            Kind = JobKind.Compile,
            State = JobState.Running,
            EnqueuedAt = BaseTimeMs,
        });
        for (var i = 1; i <= 29; i++)
        {
            var job = new ProtoBuildJob
            {
                Id = $"job_q_{i:D2}",
                ProjectId = "prj_1",
                Title = $"Queued job {i}",
                Kind = JobKind.Package,
                State = JobState.Queued,
                Position = i,
                EnqueuedAt = BaseTimeMs + i,
            };
            if (i % 3 == 0)
            {
                job.Route = new ProtoRoute { Kind = RouteKind.Cloud, CloudRunnerName = "github-windows" };
            }
            else if (i % 3 == 1)
            {
                job.NodeName = "mac-node-2";
                job.Route = new ProtoRoute { Kind = RouteKind.Node, NodeName = "mac-node-2" };
            }
            else
            {
                job.ResourceClass = ResourceClass.Heavy;
                job.Route = new ProtoRoute { Kind = RouteKind.Window };
                job.WaitingReason = "heavy_window";
            }
            snap.Jobs.Add(job);
        }

        vm.ApplyServerFrame(new ServerFrame { Snapshot = new Snapshot { Topic = "buildq", Seq = 1, Buildq = snap } });

        var queueRows = vm.GetLiveQueueRows(GuildLocale.En, BaseTimeMs);
        Assert.Equal(30, queueRows.Count);
        Assert.Equal("job_run_00", queueRows[0].Id);
        Assert.True(queueRows[0].IsRunning);
        for (var i = 1; i <= 29; i++)
        {
            Assert.Equal($"job_q_{i:D2}", queueRows[i].Id);
            Assert.Equal(i, queueRows[i].Position);
        }

        Assert.Equal("node: mac-node-2", queueRows[1].RouteLabel);
        Assert.Contains("22:00", queueRows[2].RouteLabel, StringComparison.Ordinal);
        Assert.DoesNotContain("01:00", queueRows[2].RouteLabel, StringComparison.Ordinal);
        Assert.Equal("cloud: github-windows", queueRows[3].RouteLabel);

        // Unified diff parser verification
        var diff = vm.SelectedFileDiff;
        Assert.NotNull(diff);
        Assert.Contains(diff!.Lines, l => l.Kind == UnifiedDiffLineKind.Deletion && l.OldLineNumber == 10);
        Assert.Contains(diff.Lines, l => l.Kind == UnifiedDiffLineKind.Addition && l.NewLineNumber == 10);

        // Terminal takeover RBAC: regular Member is refused
        vm.LockResource = "repo_app:main";
        vm.CurrentMember = MakeMember("mem_viewer", "Viewer", roles: "ROLE_MEMBER");
        Assert.False(vm.CanInitiateTakeover);
        Assert.False(await vm.RequestTakeoverAsync(GuildLocale.En));
        Assert.False(string.IsNullOrEmpty(vm.TakeoverErrorMessage));

        // Branch-lock conflict refusal: when another turn holds repo_app:main, Developer takeover fails with lock_held
        vm.CurrentMember = MakeMember("mem_dev", "Dev", roles: "ROLE_DEVELOPER");
        rpc.BranchLocks.Add(new WorkspaceBranchLock(
            Resource: "repo_app:main",
            HolderTurnId: "trn_other_99",
            HolderMemberId: "mem_other",
            HolderMemberName: "OtherDev",
            FencingToken: 7,
            LeaseExpiresAt: BaseTimeMs + 60_000L,
            Expired: false,
            BootId: "boot_1"));
        Assert.False(await vm.RequestTakeoverAsync(GuildLocale.En));
        Assert.False(vm.IsTakeoverActive);
        Assert.Contains("trn_other_99", vm.TakeoverErrorMessage!, StringComparison.Ordinal);

        // Lock released -> Developer acquires takeover lease, executes audited command, and releases
        rpc.BranchLocks.Clear();
        Assert.True(await vm.RequestTakeoverAsync(GuildLocale.En));
        Assert.True(vm.IsTakeoverActive);
        Assert.NotNull(vm.ActiveTakeoverLease);
        Assert.Equal(60, vm.ActiveTakeoverLease!.LeaseSeconds);
        Assert.Equal(15, vm.ActiveTakeoverLease.HeartbeatSeconds);

        var cmdRes = await vm.SendTakeoverCommandAsync("dotnet test --filter Workspace", GuildLocale.En);
        Assert.NotNull(cmdRes);
        Assert.Equal(0, cmdRes!.ExitCode);
        Assert.Single(vm.TakeoverAuditEntries);
        Assert.Equal("dotnet test --filter Workspace", vm.TakeoverAuditEntries[0].Command);
        Assert.Equal(vm.ActiveTakeoverLease.FencingToken, vm.TakeoverAuditEntries[0].FencingToken);
        Assert.Contains(vm.TerminalLog.SnapshotLines(), line => line.Contains("dotnet test", StringComparison.Ordinal));

        await vm.ReleaseTakeoverAsync();
        Assert.False(vm.IsTakeoverActive);
    }

    [Fact]
    public async Task P12_RunsHistoryViewModel_FiltersPaginationAndCancelOwnJobs()
    {
        var (clock, hubStatus, rpc) = CreateFixture("mem_alice");
        var alice = MakeMember("mem_alice", "Alice", roles: "ROLE_MEMBER");
        rpc.Projects.Add(new ProjectRecord { Id = "prj_a", Name = "Alpha" });
        rpc.Projects.Add(new ProjectRecord { Id = "prj_b", Name = "Beta" });

        for (var i = 1; i <= 15; i++)
        {
            rpc.QueueJobs.Add(new BuildJobRecord
            {
                Id = $"job_{i:D2}",
                ProjectId = i <= 10 ? "prj_a" : "prj_b",
                Title = $"Build #{i}",
                Kind = ProtoEnumName.Get(JobKind.Package),
                State = i == 1 || i == 2 ? ProtoEnumName.Get(JobState.Queued) : ProtoEnumName.Get(JobState.Succeeded),
                InitiatorId = i == 1 ? "mem_alice" : "mem_bob",
                Route = i % 2 == 0
                    ? new RouteState { Kind = ProtoEnumName.Get(RouteKind.Cloud), CloudRunnerName = "github-windows" }
                    : new RouteState { Kind = ProtoEnumName.Get(RouteKind.Hub) },
                EnqueuedAt = BaseTimeMs + (i * 1_000L),
            });
        }

        var vm = new RunsHistoryViewModel(rpc, hubStatus, clock, TimeZoneInfo.Utc)
        {
            CurrentMember = alice,
            PageSize = 5,
        };
        await vm.LoadAsync();
        vm.SeedData(projects: rpc.Projects);

        // Pagination check
        var (page1, total, page, totalPages) = vm.GetPaginatedRows(GuildLocale.En, BaseTimeMs + 20_000L);
        Assert.Equal(15, total);
        Assert.Equal(1, page);
        Assert.Equal(3, totalPages);
        Assert.Equal(5, page1.Count);

        // Route filter: Cloud only
        vm.SelectedRoute = BuildRouteFilter.Cloud;
        var cloudRows = vm.GetFilteredRows(GuildLocale.En, BaseTimeMs + 20_000L);
        Assert.Equal(7, cloudRows.Count);
        Assert.All(cloudRows, r => Assert.Equal(BuildRouteFilter.Cloud, r.RouteCategory));

        vm.ClearFilters();

        // Cancel own job succeeds for initiator (Alice), refused for Bob's job
        Assert.True(await vm.CancelOwnJobAsync("job_01"));
        Assert.Contains("job_01", rpc.RecordedCancelledJobs);
        Assert.False(await vm.CancelOwnJobAsync("job_02"));
        Assert.DoesNotContain("job_02", rpc.RecordedCancelledJobs);
    }

    // ========================================================================
    // WP-155: P09 Inbox, P16 Search, P22 Board, P29 Backlog Item, P30 Notifications
    // ========================================================================

    [Fact]
    public async Task P09_InboxViewModel_ReadOnlyFeishuApprovals_SignOff_OwnershipTransfer_AndR30TwoPerson()
    {
        var (clock, _, rpc) = CreateFixture("mem_rm");
        var releaseMgr = MakeMember("mem_rm", "ReleaseMgr", roles: "ROLE_RELEASE_MANAGER");
        var admin2 = MakeMember("mem_admin2", "SecondAdmin", roles: "ROLE_SUPER_ADMIN");

        // R6: Feishu red-line approval action labels NEVER include Approve
        var feishuEn = InboxViewModel.GetFeishuApprovalActionLabels(GuildLocale.En);
        var feishuZh = InboxViewModel.GetFeishuApprovalActionLabels(GuildLocale.ZhHans);
        Assert.Equal(new[] { "Open in Feishu" }, feishuEn);
        Assert.Equal(new[] { "在飞书中打开" }, feishuZh);

        var transfer = new OwnershipTransferRecord
        {
            Id = "own_1",
            From = new MemberRefState { MemberId = "mem_owner", Name = "Owner" },
            To = new MemberRefState { MemberId = "mem_rm", Name = "ReleaseMgr" },
            State = ProtoEnumName.Get(OwnershipTransferState.Pending),
            ExpiresAt = BaseTimeMs + (6 * 3_600_000L),
        };
        rpc.PendingTransfer = transfer;

        var tp = new TwoPersonRequestRecord
        {
            Id = "tp_1",
            Action = "signing.rotate_key",
            Target = "app_win",
            NeedsSuperAdmin = true,
            State = ProtoEnumName.Get(TwoPersonState.Pending),
            Initiator = new MemberRefState { MemberId = "mem_rm", Name = "ReleaseMgr" },
        };
        rpc.TwoPersonRequests.Add(tp);
        rpc.SignOffs["so_1"] = new SignOffRequestRecord
        {
            RequestId = "so_1",
            JobId = "job_rel_1",
            AppKey = "guildhall-win",
            Version = "1.2.0",
            BuildNumber = 42,
            State = ProtoEnumName.Get(SignOffState.Pending),
        };

        var vm = new InboxViewModel(rpc, clock) { CurrentMember = releaseMgr };
        vm.SeedState(signoffs: new[] { rpc.SignOffs["so_1"] }, twoPerson: new[] { tp }, pendingTransfer: transfer);

        // Release Manager sign-off succeeds
        Assert.True(vm.CanSignOffRelease);
        var signed = await vm.SignOffReleaseAsync("so_1", SignOffDecision.SignOff);
        Assert.NotNull(signed);
        Assert.Equal(ProtoEnumName.Get(SignOffState.SignedOff), signed!.State);

        // Ownership transfer countdown & acceptance
        Assert.True(vm.CanAcceptOwnershipTransfer(transfer, BaseTimeMs));
        Assert.False(string.IsNullOrEmpty(vm.FormatOwnershipCountdown(transfer, GuildLocale.En, BaseTimeMs)));
        var accepted = await vm.AcceptOwnershipTransferAsync("own_1");
        Assert.NotNull(accepted);
        Assert.Equal(ProtoEnumName.Get(OwnershipTransferState.Accepted), accepted!.State);

        // R30 non-self two-person confirmation guard
        Assert.True(vm.IsCallerTwoPersonInitiator(tp));
        Assert.False(vm.CanConfirmTwoPerson(tp));

        // Switch caller to second super_admin -> allowed and succeeds
        rpc.CallerMemberId = "mem_admin2";
        vm.CurrentMember = admin2;
        Assert.False(vm.IsCallerTwoPersonInitiator(tp));
        Assert.True(vm.CanConfirmTwoPerson(tp));
        var confirmed = await vm.ConfirmTwoPersonAsync("tp_1");
        Assert.NotNull(confirmed);
        Assert.Equal(ProtoEnumName.Get(TwoPersonState.Confirmed), confirmed!.State);
    }

    [Fact]
    public async Task P16_SearchViewModel_D2PrivateThreadIsolation_AndKeyboardNavigation()
    {
        var (_, _, rpc) = CreateFixture("mem_alice");
        rpc.SearchHits.Add(new SearchHitRecord("message", "msg_priv_bob", "Bob private msg", "secret text", "prj_1", "thr_bob_priv", BaseTimeMs, 1.0, true, "mem_bob"));
        rpc.SearchHits.Add(new SearchHitRecord("message", "msg_priv_alice", "Alice private msg", "my secret", "prj_1", "thr_alice_priv", BaseTimeMs + 10, 1.0, true, "mem_alice"));

        var vm = new SearchViewModel(rpc) { CurrentMember = MakeMember("mem_alice", "Alice") };
        vm.SeedLocalIndex(
            threads: new[]
            {
                new ThreadRecord { Id = "thr_shared", Title = "Shared release plan", Visibility = ProtoEnumName.Get(ThreadVisibility.Shared), CreatorId = "mem_bob" },
                new ThreadRecord { Id = "thr_alice_priv", Title = "Alice private plan", Visibility = ProtoEnumName.Get(ThreadVisibility.Private), CreatorId = "mem_alice" },
                new ThreadRecord { Id = "thr_bob_priv", Title = "Bob private plan", Visibility = ProtoEnumName.Get(ThreadVisibility.Private), CreatorId = "mem_bob" },
            });

        await vm.ExecuteSearchAsync();
        var results = vm.GetResults(GuildLocale.En);

        // Bob's private thread and private message NEVER appear
        Assert.DoesNotContain(results, r => r.Id.Contains("bob", StringComparison.OrdinalIgnoreCase));
        Assert.Contains(results, r => r.Id == "thread:thr_shared");
        Assert.Contains(results, r => r.Id == "thread:thr_alice_priv" && r.IsPrivate);
        Assert.Contains(results, r => r.Id == "message:msg_priv_alice" && r.IsPrivate);

        // Visibility filter: MyPrivateOnly
        vm.VisibilityFilter = SearchVisibilityFilter.MyPrivateOnly;
        var privResults = vm.GetResults(GuildLocale.En);
        Assert.Equal(2, privResults.Count);
        Assert.All(privResults, r => Assert.True(r.IsPrivate));

        // Keyboard Up/Down bounds
        vm.MoveSelectionDown(privResults.Count);
        Assert.Equal(1, vm.SelectedIndex);
        vm.MoveSelectionDown(privResults.Count);
        Assert.Equal(1, vm.SelectedIndex);
        vm.MoveSelectionUp();
        Assert.Equal(0, vm.SelectedIndex);
    }

    [Fact]
    public async Task P22_P29_BoardAndBacklogViewModel_MoveConflictResolution_FeishuReview_AndCustomFields()
    {
        var (_, _, rpc) = CreateFixture("mem_alice");
        var item = new BacklogItemRecord
        {
            Id = "bkl_1",
            ProjectId = "prj_1",
            Key = "GH-101",
            Title = "Ship Windows workspace",
            FieldsJson = """{"priority":"P1","assignee":"Alice","feishu_changed":true,"feishu_changed_fields":["priority"]}""",
            Version = 3,
            SyncState = ProtoEnumName.Get(SyncState.Synced),
            Card = new BoardCardState { BacklogItemId = "bkl_1", Column = "todo", SortKey = "m001", Version = 3 },
        };
        rpc.BacklogItems.Add(item);

        var boardVm = new BoardViewModel("prj_1", rpc);
        await boardVm.LoadAsync();

        // Amber "Changed in Feishu, review" / "飞书侧已变更，请复核" badge
        var enBadge = BacklogFieldsHelper.GetSyncBadge(boardVm.Items[0], GuildLocale.En);
        var zhBadge = BacklogFieldsHelper.GetSyncBadge(boardVm.Items[0], GuildLocale.ZhHans);
        Assert.Equal(BacklogSyncBadgeKind.ChangedInFeishu, enBadge.Kind);
        Assert.Equal("Changed in Feishu, review", enBadge.Label);
        Assert.Equal("飞书侧已变更，请复核", zhBadge.Label);
        Assert.Equal(StatusChipTone.Warning, enBadge.Tone);

        // Simulate concurrent server bump so local expected_version=3 triggers aborted/version_conflict
        rpc.BacklogItems[0] = rpc.BacklogItems[0] with
        {
            Version = 4,
            Card = rpc.BacklogItems[0].Card! with { Column = "review", Version = 4 },
        };

        var moved = await boardVm.MoveCardAsync("bkl_1", "in_progress");
        Assert.False(moved);
        Assert.True(boardVm.HasActiveConflict);
        Assert.True(boardVm.ActiveConflict!.IsVersionConflict);
        Assert.Equal(3, boardVm.ActiveConflict.LocalVersion);
        Assert.Equal(4, boardVm.ActiveConflict.ServerVersion);
        Assert.Contains(boardVm.ActiveConflict.Fields, f => f.Field == "column" && f.LocalValue == "in_progress" && f.RemoteValue == "review");

        // Resolve conflict by choosing Keep mine (Local) -> retries MoveBoardCard against server v4
        Assert.True(await boardVm.ResolveConflictFieldAsync("column", SyncChoice.Local));
        Assert.False(boardVm.HasActiveConflict);
        Assert.Equal("in_progress", boardVm.Items[0].Card!.Column);

        // Feishu SYNC_STATE_CONFLICT resolution
        var conflictItem = new BacklogItemRecord
        {
            Id = "bkl_2",
            ProjectId = "prj_1",
            Key = "GH-102",
            Title = "Local title",
            Version = 2,
            SyncState = ProtoEnumName.Get(SyncState.Conflict),
            Conflicts = ImmutableArray.Create(new SyncConflictState
            {
                Field = "title",
                LocalJson = "\"Local title\"",
                RemoteJson = "\"Feishu updated title\"",
                BaseJson = "\"Original title\"",
            }),
            Card = new BoardCardState { BacklogItemId = "bkl_2", Column = "todo", Version = 2 },
        };
        rpc.BacklogItems.Add(conflictItem);
        await boardVm.LoadAsync();
        boardVm.OpenFeishuConflict(conflictItem);
        Assert.True(boardVm.HasActiveConflict);
        Assert.True(await boardVm.ResolveConflictFieldAsync("title", SyncChoice.Remote));
        Assert.False(boardVm.HasActiveConflict);
        Assert.Equal("Feishu updated title", boardVm.Items.First(i => i.Id == "bkl_2").Title);

        // P29 BacklogItemViewModel structured Base custom fields save
        var itemVm = new BacklogItemViewModel("bkl_2", rpc);
        await itemVm.LoadAsync();
        itemVm.AddOrUpdateCustomField("release_train", "2026-W50");
        itemVm.PriorityDraft = "P0";
        Assert.True(await itemVm.SaveChangesAsync());
        Assert.NotNull(itemVm.SavedVersionBanner);
        Assert.Contains(itemVm.CustomFields, f => f.Key == "release_train" && f.Value == "2026-W50");
    }

    [Fact]
    public async Task P30_NotificationsViewModel_FocusHold_P0CriticalBypass_AndPreferences()
    {
        var (clock, _, rpc) = CreateFixture("mem_alice");
        var bridge = new InMemoryLocalNotificationBridge();
        var vm = new NotificationsViewModel(rpc, bridge, clock, TimeZoneInfo.Utc);

        // Activate 1-hour Focus Hold
        await vm.ApplyFocusPresetAsync(FocusHoldPreset.OneHour, BaseTimeMs);
        Assert.True(vm.IsFocusHoldActive(BaseTimeMs));
        Assert.Contains("Focus active", vm.FormatFocusStatus(GuildLocale.En, BaseTimeMs), StringComparison.Ordinal);
        Assert.Contains("专注免打扰", vm.FormatFocusStatus(GuildLocale.ZhHans, BaseTimeMs), StringComparison.Ordinal);

        // Normal mention notification is held during Focus Hold
        var normalNotif = new NotificationRecord
        {
            Id = "ntf_norm_1",
            Kind = "thread.mention",
            TitleKey = "page.p05.title",
            Ref = "thr_1",
            State = ProtoEnumName.Get(NotificationState.Unread),
            At = BaseTimeMs,
        };
        var normalRes = await vm.DispatchIncomingNotificationAsync(normalNotif, GuildLocale.En, BaseTimeMs);
        Assert.Equal(LocalNotificationDeliveryResult.HeldByFocus, normalRes);
        Assert.Empty(bridge.Posted);

        // P0 / critical alert ALWAYS bypasses Focus Hold and posts to local Windows bridge
        var criticalNotif = new NotificationRecord
        {
            Id = "ntf_crit_1",
            Kind = "ups_battery_critical",
            TitleKey = "page.p30.title",
            Ref = "alr_ups_1",
            State = ProtoEnumName.Get(NotificationState.Unread),
            At = BaseTimeMs,
            Params = ImmutableDictionary<string, string>.Empty.Add("priority", "p0"),
        };
        var critRes = await vm.DispatchIncomingNotificationAsync(criticalNotif, GuildLocale.En, BaseTimeMs);
        Assert.Equal(LocalNotificationDeliveryResult.Delivered, critRes);
        Assert.Single(bridge.Posted);
        Assert.Equal(LocalNotificationSeverity.Critical, bridge.Posted[0].Severity);
        Assert.StartsWith("guildhall://", bridge.Posted[0].DeepLink, StringComparison.Ordinal);

        // Disable push preference for thread.mention, clear Focus Hold -> suppressed by preference
        vm.TogglePreference("thread.mention", push: false);
        await vm.SavePreferencesAsync();
        Assert.True(vm.PreferencesSavedBanner);

        await vm.ApplyFocusPresetAsync(FocusHoldPreset.Clear, BaseTimeMs);
        Assert.False(vm.IsFocusHoldActive(BaseTimeMs));
        var suppressed = await vm.DispatchIncomingNotificationAsync(normalNotif, GuildLocale.En, BaseTimeMs);
        Assert.Equal(LocalNotificationDeliveryResult.SuppressedByPreference, suppressed);
    }

    // ========================================================================
    // Cross-Cutting Bilingual & Spec Invariants Audit (R6, R13, R22, R37)
    // ========================================================================

    [Fact]
    public void WorkspaceL10n_BilingualAudit_ZeroZhCn_ZeroHardcodedWindowTimes_ZeroApproveButton()
    {
        Assert.NotEmpty(WorkspaceL10n.Catalog);

        foreach (var (key, pair) in WorkspaceL10n.Catalog)
        {
            Assert.False(string.IsNullOrWhiteSpace(pair.En), $"Missing en value for key {key}");
            Assert.False(string.IsNullOrWhiteSpace(pair.ZhHans), $"Missing zh-Hans value for key {key}");

            // R22: never zh-CN
            Assert.DoesNotContain("zh-CN", pair.En, StringComparison.OrdinalIgnoreCase);
            Assert.DoesNotContain("zh-CN", pair.ZhHans, StringComparison.OrdinalIgnoreCase);

            // R13/R37: never hardcode 01:00 or 05:00 window times
            Assert.DoesNotContain("01:00", pair.En, StringComparison.Ordinal);
            Assert.DoesNotContain("05:00", pair.En, StringComparison.Ordinal);
            Assert.DoesNotContain("01:00", pair.ZhHans, StringComparison.Ordinal);
            Assert.DoesNotContain("05:00", pair.ZhHans, StringComparison.Ordinal);

            // R6: zero "Approve" button labels
            Assert.NotEqual("Approve", pair.En.Trim(), StringComparer.OrdinalIgnoreCase);
            Assert.NotEqual("批准", pair.ZhHans.Trim(), StringComparer.Ordinal);
        }

        // Dynamic placeholders verified on window strings
        var rangeEn = WorkspaceL10n.Format(GuildLocale.En, "win.home.window.scheduleRange", ("start", "22:00"), ("end", "02:00"));
        var rangeZh = WorkspaceL10n.Format(GuildLocale.ZhHans, "win.home.window.scheduleRange", ("start", "22:00"), ("end", "02:00"));
        Assert.Contains("22:00", rangeEn, StringComparison.Ordinal);
        Assert.Contains("02:00", rangeEn, StringComparison.Ordinal);
        Assert.Contains("22:00", rangeZh, StringComparison.Ordinal);
        Assert.Contains("02:00", rangeZh, StringComparison.Ordinal);
    }
}
