// Canonical pure immutable reducer for topic `hub` and connection-wide `HubStatus` frames
// (matching backend/internal/stream/reducers/hub.go).

using System.Collections.Immutable;
using System.Text.Json.Serialization;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;

namespace GuildHall.Core.State.Reducers;

/// <summary>Canonical immutable reducer state for topic <c>hub</c>.</summary>
public sealed record HubState : ITopicState
{
    [JsonPropertyName("topic")] public string Topic { get; init; } = "hub";
    [JsonPropertyName("last_seq")] public long LastSeq { get; init; }
    [JsonPropertyName("has_snapshot")] public bool HasSnapshot { get; init; }
    [JsonPropertyName("needs_resync")] public bool NeedsResync { get; init; }
    [JsonPropertyName("resync_reason")] public string ResyncReason { get; init; } = string.Empty;
    [JsonPropertyName("resync_from_seq")] public long ResyncFromSeq { get; init; }
    [JsonPropertyName("last_outcome")] public string LastOutcome { get; init; } = ReducerOutcome.None;

    [JsonPropertyName("status")] public HubStatusState? Status { get; init; }
    [JsonPropertyName("header_indicator")] public HeaderIndicatorState HeaderIndicator { get; init; } = new();
    [JsonPropertyName("open_alerts")] public ImmutableArray<AlertRecord> OpenAlerts { get; init; } = ImmutableArray<AlertRecord>.Empty;
    [JsonPropertyName("on_duty")] public OnDutyNowState? OnDuty { get; init; }
    [JsonPropertyName("nodes")] public ImmutableArray<BuildNodeRecord> Nodes { get; init; } = ImmutableArray<BuildNodeRecord>.Empty;
    [JsonPropertyName("nodes_count")] public int NodesCount { get; init; }
    [JsonPropertyName("pending_two_person")] public ImmutableArray<TwoPersonRequestRecord> PendingTwoPerson { get; init; } = ImmutableArray<TwoPersonRequestRecord>.Empty;
    [JsonPropertyName("guards")] public ImmutableDictionary<string, HubGuardState> Guards { get; init; } = ImmutableDictionary<string, HubGuardState>.Empty;
    [JsonPropertyName("missed_schedules")] public ImmutableArray<MissedJobRefState> MissedSchedules { get; init; } = ImmutableArray<MissedJobRefState>.Empty;
    [JsonPropertyName("members")] public ImmutableArray<MemberRecord> Members { get; init; } = ImmutableArray<MemberRecord>.Empty;
    [JsonPropertyName("roles")] public ImmutableArray<RoleGrantRecord> Roles { get; init; } = ImmutableArray<RoleGrantRecord>.Empty;
    [JsonPropertyName("ownership_transfer")] public OwnershipTransferRecord? OwnershipTransfer { get; init; }
    [JsonPropertyName("handovers")] public ImmutableArray<HandoverRecord> Handovers { get; init; } = ImmutableArray<HandoverRecord>.Empty;
    [JsonPropertyName("window_setting")] public WindowChangedRecord? WindowSetting { get; init; }
    [JsonPropertyName("storage")] public StorageStatusRecord? Storage { get; init; }
    [JsonPropertyName("tests")] public ImmutableArray<TestRecord> Tests { get; init; } = ImmutableArray<TestRecord>.Empty;
    [JsonPropertyName("cloud_runners")] public ImmutableArray<CloudRunnerRecord> CloudRunners { get; init; } = ImmutableArray<CloudRunnerRecord>.Empty;
    [JsonPropertyName("settings")] public ImmutableArray<SettingChangedRecord> Settings { get; init; } = ImmutableArray<SettingChangedRecord>.Empty;
    [JsonPropertyName("client_errors_count")] public int ClientErrorsCount { get; init; }
    [JsonPropertyName("recent_privacy_acks")] public ImmutableArray<PrivacyAckRecord> RecentPrivacyAcks { get; init; } = ImmutableArray<PrivacyAckRecord>.Empty;
    [JsonPropertyName("windows_signing_provider")] public WindowsSigningProviderRecord? WindowsSigningProvider { get; init; }
    [JsonPropertyName("developer_accounts")] public ImmutableArray<DeveloperAccountRecord> DeveloperAccounts { get; init; } = ImmutableArray<DeveloperAccountRecord>.Empty;
    [JsonPropertyName("devinfo_remote")] public DevinfoRemoteRecord? DevinfoRemote { get; init; }
    [JsonPropertyName("checklists")] public ImmutableArray<ChecklistRunRecord> Checklists { get; init; } = ImmutableArray<ChecklistRunRecord>.Empty;

    public static HubState Initial() => new() { Topic = "hub" };

    internal HubState WithBase(BaseState b) => this with
    {
        Topic = b.Topic,
        LastSeq = b.LastSeq,
        HasSnapshot = b.HasSnapshot,
        NeedsResync = b.NeedsResync,
        ResyncReason = b.ResyncReason,
        ResyncFromSeq = b.ResyncFromSeq,
        LastOutcome = b.LastOutcome,
    };
}

/// <summary>Pure immutable reducer for topic <c>hub</c> and connection-wide <c>HubStatus</c> frames.</summary>
public static class HubReducer
{
    public static int DegradedPriority(string kind)
    {
        if (kind == ProtoEnumName.Get(DegradedKind.HubUnreachable)) return 1;
        if (kind == ProtoEnumName.Get(DegradedKind.OnBattery)) return 2;
        if (kind == ProtoEnumName.Get(DegradedKind.MemoryPressure)) return 3;
        if (kind == ProtoEnumName.Get(DegradedKind.DiskLow)) return 4;
        if (kind == ProtoEnumName.Get(DegradedKind.QueuePaused)) return 5;
        if (kind == ProtoEnumName.Get(DegradedKind.WindowActive)) return 6;
        return 99;
    }

    public static ImmutableArray<string> SortDegradedKinds(IEnumerable<string> kinds)
    {
        var unspec = ProtoEnumName.Get(DegradedKind.Unspecified);
        var seen = new HashSet<string>(StringComparer.Ordinal);
        var list = new List<string>();
        foreach (var k in kinds)
        {
            if (string.IsNullOrEmpty(k) || k == unspec || !seen.Add(k))
            {
                continue;
            }

            list.Add(k);
        }

        list.Sort(static (a, b) =>
        {
            var pa = DegradedPriority(a);
            var pb = DegradedPriority(b);
            return pa != pb ? pa.CompareTo(pb) : string.CompareOrdinal(a, b);
        });
        return list.ToImmutableArray();
    }

    /// <summary>Derives the canonical header indicator projection per Dev Plan §2.7 and Master Plan C2.</summary>
    public static HeaderIndicatorState DeriveHeaderIndicator(HubStatusState? status)
    {
        if (status is null || status.Degraded.IsEmpty)
        {
            return new HeaderIndicatorState
            {
                Visible = false,
                PrimaryKind = string.Empty,
                ExtraCount = 0,
                AffectsMe = status is not null ? SortDegradedKinds(status.AffectsMe) : ImmutableArray<string>.Empty,
            };
        }

        var sorted = SortDegradedKinds(status.Degraded.Select(static r => r.Kind));
        if (sorted.IsEmpty)
        {
            return new HeaderIndicatorState
            {
                Visible = false,
                PrimaryKind = string.Empty,
                ExtraCount = 0,
                AffectsMe = SortDegradedKinds(status.AffectsMe),
            };
        }

        return new HeaderIndicatorState
        {
            Visible = true,
            PrimaryKind = sorted[0],
            ExtraCount = sorted.Length - 1,
            AffectsMe = SortDegradedKinds(status.AffectsMe),
        };
    }

    public static HubState Reduce(HubState prev, ServerFrame? frame)
    {
        if (frame is null)
        {
            return prev with { LastOutcome = ReducerOutcome.Ignored };
        }

        return frame.FrameCase switch
        {
            ServerFrame.FrameOneofCase.Snapshot => ReduceSnapshot(prev, frame.Snapshot),
            ServerFrame.FrameOneofCase.Event => ReduceEvent(prev, frame.Event),
            ServerFrame.FrameOneofCase.Batch => frame.Batch is null || frame.Batch.Events.Count == 0
                ? prev with { LastOutcome = ReducerOutcome.Ignored }
                : ReducerGate.ReduceBatch(prev, frame.Batch, ReduceEvent),
            ServerFrame.FrameOneofCase.Resync => prev.WithBase(ReducerGate.ApplyResync(((ITopicState)prev).ProtocolBase, frame.Resync, TopicKind.Hub)),
            ServerFrame.FrameOneofCase.HubStatus => ReduceHubStatusFrame(prev, frame.HubStatus),
            _ => prev with { LastOutcome = ReducerOutcome.Ignored },
        };
    }

    private static HubState ReduceHubStatusFrame(HubState prev, HubStatus? hubStatus)
    {
        if (hubStatus is null)
        {
            return prev with { LastOutcome = ReducerOutcome.Ignored };
        }

        var status = FromHubStatus(hubStatus);
        return prev with
        {
            Status = status,
            HeaderIndicator = DeriveHeaderIndicator(status),
            OnDuty = status?.OnDuty ?? prev.OnDuty,
            LastOutcome = ReducerOutcome.HubStatus,
        };
    }

    private static HubState ReduceSnapshot(HubState prev, Snapshot? snap)
    {
        if (snap is null || !ReducerGate.CheckTopicMatch(prev.Topic, snap.Topic, TopicKind.Hub))
        {
            return prev with { LastOutcome = ReducerOutcome.IgnoredTopic };
        }

        if (snap.StateCase != Snapshot.StateOneofCase.Hub || snap.Hub is null)
        {
            return prev with { LastOutcome = ReducerOutcome.Ignored };
        }

        var data = snap.Hub;
        var status = FromHubStatus(data.Status);
        var nodes = data.Nodes.Select(FromBuildNode).ToImmutableArray();
        return HubState.Initial().WithBase(ReducerGate.ResetForSnapshot(snap.Topic, snap.Seq)) with
        {
            Status = status,
            HeaderIndicator = DeriveHeaderIndicator(status),
            OpenAlerts = data.OpenAlerts.Select(FromAlert).ToImmutableArray(),
            OnDuty = FromOnDutyNow(data.OnDuty),
            Nodes = nodes,
            NodesCount = nodes.Length,
            PendingTwoPerson = data.PendingTwoPerson.Select(FromTwoPerson).ToImmutableArray(),
        };
    }

    private static HubState ReduceEvent(HubState prev, Event ev)
    {
        var (proceed, nextBase) = ReducerGate.EvaluateEvent(((ITopicState)prev).ProtocolBase, ev, TopicKind.Hub);
        var next = prev.WithBase(nextBase);
        if (!proceed)
        {
            return next;
        }

        switch (ev.PayloadCase)
        {
            case Event.PayloadOneofCase.HubProfile:
                if (ev.HubProfile?.Profile is not null)
                {
                    var st = (next.Status ?? new HubStatusState()) with { Profile = FromHubProfile(ev.HubProfile.Profile) };
                    next = next with { Status = st };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.HubGuard:
                if (ev.HubGuard is not null)
                {
                    var g = ev.HubGuard.Guard;
                    next = next with
                    {
                        Guards = next.Guards.SetItem(g, new HubGuardState
                        {
                            Guard = g,
                            Level = ev.HubGuard.Level,
                            Detail = ev.HubGuard.Detail,
                        }),
                    };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.HubWindow:
                if (ev.HubWindow is not null)
                {
                    var st = next.Status ?? new HubStatusState();
                    var win = ev.HubWindow.Window is not null ? FromWindowStatus(ev.HubWindow.Window) : st.Window;
                    if (win is not null)
                    {
                        win = win with
                        {
                            ManualBy = !string.IsNullOrEmpty(ev.HubWindow.ManualBy) ? ev.HubWindow.ManualBy : win.ManualBy,
                            ManualAt = ev.HubWindow.HasManualAt ? ev.HubWindow.ManualAt : win.ManualAt,
                        };
                    }

                    st = st with { Window = win };
                    next = next with { Status = st, HeaderIndicator = DeriveHeaderIndicator(st) };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.NodeState:
                if (ev.NodeState?.Node is not null)
                {
                    var rec = FromBuildNode(ev.NodeState.Node);
                    var nodes = ProtoConverters.Upsert(next.Nodes, rec, n => n.Id == rec.Id);
                    next = next with { Nodes = nodes, NodesCount = nodes.Length };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.NodesChanged:
                if (ev.NodesChanged is not null)
                {
                    next = next with { NodesCount = ev.NodesChanged.Count };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.ScheduleMissed:
                if (ev.ScheduleMissed?.Job is not null)
                {
                    var j = ev.ScheduleMissed.Job;
                    var rec = new MissedJobRefState { Job = j.Job, DueAt = j.DueAt, Reason = j.Reason };
                    next = next with
                    {
                        MissedSchedules = ProtoConverters.Upsert(next.MissedSchedules, rec, m => m.Job == rec.Job && m.DueAt == rec.DueAt),
                    };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.AlertRaised:
                return ApplyAlertUpsert(next, ev.AlertRaised);

            case Event.PayloadOneofCase.AlertAcked:
                return ApplyAlertUpsert(next, ev.AlertAcked);

            case Event.PayloadOneofCase.AlertAssigned:
                return ApplyAlertUpsert(next, ev.AlertAssigned);

            case Event.PayloadOneofCase.AlertResolved:
                return ApplyAlertRemoval(next, ev.AlertResolved);

            case Event.PayloadOneofCase.AlertCleared:
                return ApplyAlertRemoval(next, ev.AlertCleared);

            case Event.PayloadOneofCase.OndutyChanged:
                if (ev.OndutyChanged is not null)
                {
                    var od = FromOnDutyNow(ev.OndutyChanged.OnDuty);
                    var st = (next.Status ?? new HubStatusState()) with { OnDuty = od };
                    next = next with { OnDuty = od, Status = st };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.MemberProvisioned:
                return ApplyMemberUpsert(next, ev.MemberProvisioned);

            case Event.PayloadOneofCase.MemberActivated:
                return ApplyMemberUpsert(next, ev.MemberActivated);

            case Event.PayloadOneofCase.MemberDeactivated:
                return ApplyMemberUpsert(next, ev.MemberDeactivated);

            case Event.PayloadOneofCase.MemberReactivated:
                return ApplyMemberUpsert(next, ev.MemberReactivated);

            case Event.PayloadOneofCase.MemberUpdated:
                return ApplyMemberUpsert(next, ev.MemberUpdated);

            case Event.PayloadOneofCase.RoleGranted:
                if (ev.RoleGranted?.Grant is not null)
                {
                    var grant = ProtoConverters.FromRoleGrant(ev.RoleGranted.Grant);
                    var roles = ProtoConverters.Upsert(next.Roles, grant, g => g.CanonicalKey == grant.CanonicalKey);
                    var members = next.Members;
                    for (var i = 0; i < members.Length; i++)
                    {
                        if (members[i].Id == grant.MemberId)
                        {
                            members = members.SetItem(i, members[i] with
                            {
                                Roles = ProtoConverters.Upsert(members[i].Roles, grant, g => g.CanonicalKey == grant.CanonicalKey),
                            });
                        }
                    }

                    next = next with { Roles = roles, Members = members };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.RoleRevoked:
                if (ev.RoleRevoked?.Grant is not null)
                {
                    var grant = ProtoConverters.FromRoleGrant(ev.RoleRevoked.Grant);
                    var key = grant.CanonicalKey;
                    var roles = ProtoConverters.RemoveWhere(next.Roles, g => g.CanonicalKey == key);
                    var members = next.Members;
                    for (var i = 0; i < members.Length; i++)
                    {
                        if (members[i].Id == grant.MemberId)
                        {
                            members = members.SetItem(i, members[i] with
                            {
                                Roles = ProtoConverters.RemoveWhere(members[i].Roles, g => g.CanonicalKey == key),
                            });
                        }
                    }

                    next = next with { Roles = roles, Members = members };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.OwnershipTransferStarted:
                if (ev.OwnershipTransferStarted is not null)
                {
                    next = next with { OwnershipTransfer = ProtoConverters.FromOwnershipTransfer(ev.OwnershipTransferStarted.Transfer) };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.OwnershipTransferred:
                if (ev.OwnershipTransferred is not null)
                {
                    var tr = ProtoConverters.FromOwnershipTransfer(ev.OwnershipTransferred.Transfer);
                    var members = next.Members;
                    if (tr is not null)
                    {
                        for (var i = 0; i < members.Length; i++)
                        {
                            if (tr.To is not null && members[i].Id == tr.To.MemberId)
                            {
                                members = members.SetItem(i, members[i] with { IsOwner = true });
                            }
                            else if (tr.From is not null && members[i].Id == tr.From.MemberId)
                            {
                                members = members.SetItem(i, members[i] with { IsOwner = false });
                            }
                        }
                    }

                    next = next with { OwnershipTransfer = tr, Members = members };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.HandoverStarted:
                return ApplyHandover(next, ev.HandoverStarted, completed: false);

            case Event.PayloadOneofCase.HandoverItemResolved:
                return ApplyHandover(next, ev.HandoverItemResolved, completed: false);

            case Event.PayloadOneofCase.HandoverCompleted:
                return ApplyHandover(next, ev.HandoverCompleted, completed: true);

            case Event.PayloadOneofCase.TwopersonRequested:
                if (ev.TwopersonRequested?.Request is not null)
                {
                    var rec = FromTwoPerson(ev.TwopersonRequested.Request);
                    next = next with { PendingTwoPerson = ProtoConverters.Upsert(next.PendingTwoPerson, rec, x => x.Id == rec.Id) };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.TwopersonConfirmed:
                if (ev.TwopersonConfirmed?.Request is not null)
                {
                    var rec = FromTwoPerson(ev.TwopersonConfirmed.Request);
                    var pending = IsTwoPersonPending(rec.State)
                        ? ProtoConverters.Upsert(next.PendingTwoPerson, rec, x => x.Id == rec.Id)
                        : ProtoConverters.RemoveWhere(next.PendingTwoPerson, x => x.Id == rec.Id);
                    next = next with { PendingTwoPerson = pending };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.TwopersonCancelled:
                if (ev.TwopersonCancelled?.Request is not null)
                {
                    var id = ev.TwopersonCancelled.Request.Id;
                    next = next with { PendingTwoPerson = ProtoConverters.RemoveWhere(next.PendingTwoPerson, x => x.Id == id) };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.TwopersonExpired:
                if (ev.TwopersonExpired?.Request is not null)
                {
                    var id = ev.TwopersonExpired.Request.Id;
                    next = next with { PendingTwoPerson = ProtoConverters.RemoveWhere(next.PendingTwoPerson, x => x.Id == id) };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.WindowChanged:
                if (ev.WindowChanged is not null)
                {
                    var w = ev.WindowChanged;
                    ExclusiveWindowSettingState? setting = null;
                    var status = next.Status;
                    if (w.Setting is not null)
                    {
                        var days = ProtoConverters.ToStrings(w.Setting.Days);
                        setting = new ExclusiveWindowSettingState
                        {
                            Enabled = w.Setting.Enabled,
                            Start = w.Setting.Start,
                            End = w.Setting.End,
                            Days = days,
                            Tz = w.Setting.Tz,
                        };
                        if (status?.Window is not null)
                        {
                            status = status with
                            {
                                Window = status.Window with
                                {
                                    Enabled = w.Setting.Enabled,
                                    Start = w.Setting.Start,
                                    End = w.Setting.End,
                                    Days = days,
                                    ConfigVersion = w.Version,
                                },
                            };
                        }
                    }

                    next = next with
                    {
                        Status = status,
                        WindowSetting = new WindowChangedRecord
                        {
                            Setting = setting,
                            Version = w.Version,
                            By = w.By,
                            DerivedTimes = ProtoConverters.ToStringMap(w.DerivedTimes),
                        },
                    };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.StorageStatus:
                if (ev.StorageStatus is not null)
                {
                    var s = ev.StorageStatus;
                    next = next with
                    {
                        Storage = new StorageStatusRecord
                        {
                            ArchiveStatus = ProtoEnumName.Get(s.ArchiveStatus),
                            LastPushAt = ProtoConverters.Opt(s.HasLastPushAt, s.LastPushAt),
                            LagSeconds = ProtoConverters.Opt(s.HasLagSeconds, s.LagSeconds),
                            Targets = s.Targets.Select(FromBackupTarget).ToImmutableArray(),
                        },
                    };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.TestProgress:
                if (ev.TestProgress is not null)
                {
                    next = next with { Tests = UpsertTest(next.Tests, ev.TestProgress) };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.TestCompleted:
                if (ev.TestCompleted is not null)
                {
                    next = next with { Tests = UpsertTest(next.Tests, ev.TestCompleted) };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.CloudrunnerChanged:
                if (ev.CloudrunnerChanged?.Runner is not null)
                {
                    var rec = FromCloudRunner(ev.CloudrunnerChanged.Runner);
                    next = next with { CloudRunners = ProtoConverters.Upsert(next.CloudRunners, rec, r => r.Id == rec.Id) };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.SettingChanged:
                if (ev.SettingChanged is not null)
                {
                    var sc = ev.SettingChanged;
                    var rec = new SettingChangedRecord
                    {
                        Key = sc.Key,
                        Scope = ProtoEnumName.Get(sc.Scope),
                        OldJson = sc.OldJson,
                        NewJson = sc.NewJson,
                        Version = sc.Version,
                        By = sc.By,
                    };
                    next = next with
                    {
                        Settings = ProtoConverters.Upsert(next.Settings, rec, x => x.Key == rec.Key && x.Scope == rec.Scope),
                    };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.ClientErrorsChanged:
                if (ev.ClientErrorsChanged is not null)
                {
                    next = next with { ClientErrorsCount = ev.ClientErrorsChanged.Count };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.PrivacyAcked:
                if (ev.PrivacyAcked is not null)
                {
                    var pa = ev.PrivacyAcked;
                    var rec = new PrivacyAckRecord
                    {
                        MemberId = pa.MemberId,
                        Version = pa.Version,
                        Client = pa.Client,
                        DeviceId = pa.DeviceId,
                    };
                    next = next with
                    {
                        RecentPrivacyAcks = ProtoConverters.Upsert(next.RecentPrivacyAcks, rec, x => x.MemberId == rec.MemberId),
                    };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.SigningWindowsProviderChanged:
                if (ev.SigningWindowsProviderChanged?.Provider is not null)
                {
                    next = next with { WindowsSigningProvider = FromWindowsSigningProvider(ev.SigningWindowsProviderChanged.Provider) };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.SigningWindowsTest:
                if (ev.SigningWindowsTest is not null)
                {
                    var tests = UpsertTest(next.Tests, ev.SigningWindowsTest);
                    var wsp = next.WindowsSigningProvider;
                    if (wsp is not null && ev.SigningWindowsTest.Result is not null)
                    {
                        wsp = wsp with { LastTest = ProtoConverters.FromTestResult(ev.SigningWindowsTest.Result) };
                    }

                    next = next with { Tests = tests, WindowsSigningProvider = wsp };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.DeveloperAccountSaved:
                return ApplyDevAccount(next, ev.DeveloperAccountSaved);

            case Event.PayloadOneofCase.DeveloperAccountChecked:
                return ApplyDevAccount(next, ev.DeveloperAccountChecked);

            case Event.PayloadOneofCase.DeveloperAccountConfirmed:
                return ApplyDevAccount(next, ev.DeveloperAccountConfirmed);

            case Event.PayloadOneofCase.DevinfoRemoteSaved:
                if (ev.DevinfoRemoteSaved?.Remote is not null)
                {
                    next = next with { DevinfoRemote = FromDevinfoRemote(ev.DevinfoRemoteSaved.Remote) };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.DevinfoRemoteTested:
                if (ev.DevinfoRemoteTested is not null)
                {
                    var tests = UpsertTest(next.Tests, ev.DevinfoRemoteTested);
                    var remote = next.DevinfoRemote;
                    if (remote is not null && ev.DevinfoRemoteTested.Result is not null)
                    {
                        remote = remote with { LastTest = ProtoConverters.FromTestResult(ev.DevinfoRemoteTested.Result) };
                    }

                    next = next with { Tests = tests, DevinfoRemote = remote };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.DevinfoDriftReported:
                if (ev.DevinfoDriftReported?.Remote is not null)
                {
                    next = next with { DevinfoRemote = FromDevinfoRemote(ev.DevinfoDriftReported.Remote) };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.ChecklistStarted:
                return ApplyChecklist(next, ev.ChecklistStarted);

            case Event.PayloadOneofCase.ChecklistStepUpdated:
                return ApplyChecklist(next, ev.ChecklistStepUpdated);

            case Event.PayloadOneofCase.ChecklistCompleted:
                return ApplyChecklist(next, ev.ChecklistCompleted);

            case Event.PayloadOneofCase.ChecklistCancelled:
                return ApplyChecklist(next, ev.ChecklistCancelled);

            default:
                return next with { LastOutcome = ReducerOutcome.UnknownEvent };
        }
    }

    private static HubState ApplyAlertUpsert(HubState next, AlertPayload? payload)
    {
        if (payload is not null)
        {
            var alerts = payload.Alert is not null
                ? ProtoConverters.Upsert(next.OpenAlerts, FromAlert(payload.Alert), a => a.Id == payload.Alert.Id)
                : next.OpenAlerts;
            var counts = payload.OpenCounts is not null ? FromAlertCounts(payload.OpenCounts) : RecomputeAlertCounts(alerts);
            var st = (next.Status ?? new HubStatusState()) with { Alerts = counts };
            next = next with { OpenAlerts = alerts, Status = st };
        }

        return next with { LastOutcome = ReducerOutcome.Applied };
    }

    private static HubState ApplyAlertRemoval(HubState next, AlertPayload? payload)
    {
        if (payload is not null)
        {
            var alerts = payload.Alert is not null
                ? ProtoConverters.RemoveWhere(next.OpenAlerts, a => a.Id == payload.Alert.Id)
                : next.OpenAlerts;
            var counts = payload.OpenCounts is not null ? FromAlertCounts(payload.OpenCounts) : RecomputeAlertCounts(alerts);
            var st = (next.Status ?? new HubStatusState()) with { Alerts = counts };
            next = next with { OpenAlerts = alerts, Status = st };
        }

        return next with { LastOutcome = ReducerOutcome.Applied };
    }

    private static AlertCountsState RecomputeAlertCounts(ImmutableArray<AlertRecord> alerts)
    {
        var resolved = ProtoEnumName.Get(AlertState.Resolved);
        var openState = ProtoEnumName.Get(AlertState.Open);
        var crit = ProtoEnumName.Get(AlertSeverity.Critical);
        var warn = ProtoEnumName.Get(AlertSeverity.Warning);
        var info = ProtoEnumName.Get(AlertSeverity.Info);

        int open = 0, c = 0, w = 0, i = 0, unack = 0;
        foreach (var a in alerts)
        {
            if (a.State == resolved)
            {
                continue;
            }

            open++;
            if (a.Severity == crit) c++;
            else if (a.Severity == warn) w++;
            else if (a.Severity == info) i++;

            if (a.State == openState)
            {
                unack++;
            }
        }

        return new AlertCountsState { Open = open, Critical = c, Warning = w, Info = i, Unacknowledged = unack };
    }

    private static HubState ApplyMemberUpsert(HubState next, MemberPayload? payload)
    {
        if (payload?.Member is not null)
        {
            var rec = ProtoConverters.FromMember(payload.Member)!;
            next = next with { Members = ProtoConverters.Upsert(next.Members, rec, m => m.Id == rec.Id) };
        }

        return next with { LastOutcome = ReducerOutcome.Applied };
    }

    private static HubState ApplyHandover(HubState next, HandoverPayload? payload, bool completed)
    {
        if (payload is not null)
        {
            var list = next.Handovers;
            var idx = -1;
            for (var i = 0; i < list.Length; i++)
            {
                if (list[i].HandoverId == payload.HandoverId)
                {
                    idx = i;
                    break;
                }
            }

            HandoverRecord target;
            if (idx == -1)
            {
                target = new HandoverRecord
                {
                    HandoverId = payload.HandoverId,
                    MemberId = payload.MemberId,
                    OpenItems = payload.OpenItems,
                    Completed = completed,
                };
            }
            else
            {
                var cur = list[idx];
                target = cur with
                {
                    MemberId = !string.IsNullOrEmpty(payload.MemberId) ? payload.MemberId : cur.MemberId,
                    OpenItems = payload.OpenItems,
                    Completed = completed || cur.Completed,
                };
            }

            if (payload.Item is not null)
            {
                var item = FromHandoverItem(payload.Item);
                target = target with { Items = ProtoConverters.Upsert(target.Items, item, x => x.Id == item.Id) };
            }

            list = idx == -1 ? list.Add(target) : list.SetItem(idx, target);
            next = next with { Handovers = list };
        }

        return next with { LastOutcome = ReducerOutcome.Applied };
    }

    private static HubState ApplyDevAccount(HubState next, DeveloperAccountPayload? payload)
    {
        if (payload?.Account is not null)
        {
            var rec = FromDeveloperAccount(payload.Account);
            next = next with { DeveloperAccounts = ProtoConverters.Upsert(next.DeveloperAccounts, rec, x => x.Id == rec.Id) };
        }

        return next with { LastOutcome = ReducerOutcome.Applied };
    }

    private static HubState ApplyChecklist(HubState next, ChecklistPayload? payload)
    {
        if (payload?.Run is not null)
        {
            var rec = FromChecklistRun(payload.Run);
            next = next with { Checklists = ProtoConverters.Upsert(next.Checklists, rec, x => x.Id == rec.Id) };
        }

        return next with { LastOutcome = ReducerOutcome.Applied };
    }

    private static ImmutableArray<TestRecord> UpsertTest(ImmutableArray<TestRecord> list, TestPayload p)
    {
        var rec = new TestRecord
        {
            TestId = p.TestId,
            Kind = p.Kind,
            SubjectId = p.SubjectId,
            Result = ProtoConverters.FromTestResult(p.Result),
        };
        return ProtoConverters.Upsert(list, rec, t => t.TestId == rec.TestId);
    }

    private static bool IsTwoPersonPending(string state)
        => state == ProtoEnumName.Get(TwoPersonState.Pending) ||
           state == ProtoEnumName.Get(TwoPersonState.SoloDelayed);

    // ---- Hub Proto Converters ----

    public static HubProfileState? FromHubProfile(HubProfile? p) => p is null
        ? null
        : new HubProfileState
        {
            Name = ProtoEnumName.Get(p.Name),
            MemoryBytes = p.MemoryBytes,
            DiskClass = p.DiskClass,
            Forced = p.Forced,
            RestartNeeded = p.RestartNeeded,
            DisplayName = p.DisplayName,
            DisplayKey = p.DisplayKey,
            Detected = ProtoEnumName.Get(p.Detected),
        };

    public static WindowStatusState? FromWindowStatus(WindowStatus? w) => w is null
        ? null
        : new WindowStatusState
        {
            Enabled = w.Enabled,
            Effective = w.Effective,
            Active = w.Active,
            Manual = w.Manual,
            ManualBy = w.ManualBy,
            ManualAt = ProtoConverters.Opt(w.HasManualAt, w.ManualAt),
            Start = w.Start,
            End = w.End,
            Days = ProtoConverters.ToStrings(w.Days),
            NextStartAt = ProtoConverters.Opt(w.HasNextStartAt, w.NextStartAt),
            NextEndAt = ProtoConverters.Opt(w.HasNextEndAt, w.NextEndAt),
            State = ProtoEnumName.Get(w.State),
            HeavyJobsWaiting = w.HeavyJobsWaiting,
            ConfigVersion = w.ConfigVersion,
        };

    public static AlertCountsState? FromAlertCounts(AlertCounts? c) => c is null
        ? null
        : new AlertCountsState
        {
            Open = c.Open,
            Critical = c.Critical,
            Warning = c.Warning,
            Info = c.Info,
            Unacknowledged = c.Unacknowledged,
        };

    public static OnDutyNowState? FromOnDutyNow(OnDutyNow? o) => o is null
        ? null
        : new OnDutyNowState
        {
            RosterConfigured = o.RosterConfigured,
            Primary = o.Primary is null ? null : new OnDutyPersonState { MemberId = o.Primary.MemberId, Name = o.Primary.Name, Until = o.Primary.Until },
            Backup = o.Backup is null ? null : new OnDutyPersonState { MemberId = o.Backup.MemberId, Name = o.Backup.Name, Until = o.Backup.Until },
        };

    public static HubStatusState? FromHubStatus(HubStatus? hs)
    {
        if (hs is null)
        {
            return null;
        }

        return new HubStatusState
        {
            SentAt = hs.SentAt,
            Degraded = hs.Degraded.Select(d => new DegradedReasonState
            {
                Kind = ProtoEnumName.Get(d.Kind),
                Since = d.Since,
                ExpectedUntil = ProtoConverters.Opt(d.HasExpectedUntil, d.ExpectedUntil),
                ExpectedDurationS = ProtoConverters.Opt(d.HasExpectedDurationS, d.ExpectedDurationS),
                Params = ProtoConverters.ToStringMap(d.Params),
            }).ToImmutableArray(),
            AffectsMe = hs.AffectsMe.Select(ProtoEnumName.Get).ToImmutableArray(),
            Memory = hs.Memory is null
                ? null
                : new MemoryStatusState
                {
                    Pressure = ProtoEnumName.Get(hs.Memory.Pressure),
                    UsedBytes = hs.Memory.UsedBytes,
                    TotalBytes = hs.Memory.TotalBytes,
                    SwapBytes = hs.Memory.SwapBytes,
                    CompressedBytes = hs.Memory.CompressedBytes,
                    SwapWritesTodayBytes = hs.Memory.SwapWritesTodayBytes,
                },
            Disk = hs.Disk is null
                ? null
                : new DiskStatusState
                {
                    UsedPercent = hs.Disk.UsedPercent,
                    Level = hs.Disk.Level,
                    FreeBytes = hs.Disk.FreeBytes,
                },
            Queue = hs.Queue is null
                ? null
                : new HubQueueStatusState
                {
                    Paused = hs.Queue.Paused,
                    PausedBy = hs.Queue.PausedBy,
                    PausedAt = ProtoConverters.Opt(hs.Queue.HasPausedAt, hs.Queue.PausedAt),
                    Length = hs.Queue.Length,
                    RunningJobId = hs.Queue.RunningJobId,
                    RunningRoute = hs.Queue.RunningRoute,
                },
            Profile = FromHubProfile(hs.Profile),
            Window = FromWindowStatus(hs.Window),
            Ups = hs.Ups is null
                ? null
                : new UpsStatusState
                {
                    Present = hs.Ups.Present,
                    OnBattery = hs.Ups.OnBattery,
                    Percent = hs.Ups.Percent,
                    MinutesLeft = hs.Ups.MinutesLeft,
                    State = ProtoEnumName.Get(hs.Ups.State),
                },
            KillSwitch = hs.KillSwitch is null
                ? null
                : new KillSwitchStatusState
                {
                    On = hs.KillSwitch.On,
                    Scope = hs.KillSwitch.Scope,
                    IncludeBuildIntake = hs.KillSwitch.IncludeBuildIntake,
                },
            Recovering = hs.Recovering,
            Alerts = FromAlertCounts(hs.Alerts),
            OnDuty = FromOnDutyNow(hs.OnDuty),
        };
    }

    private static AlertRecord FromAlert(Alert a) => new()
    {
        Id = a.Id,
        Kind = a.Kind,
        Severity = ProtoEnumName.Get(a.Severity),
        State = ProtoEnumName.Get(a.State),
        Source = a.Source,
        SubjectRef = a.SubjectRef,
        TitleKey = a.TitleKey,
        Params = ProtoConverters.ToStringMap(a.Params),
        CreatedAt = a.CreatedAt,
        LastSeenAt = a.LastSeenAt,
        Count = a.Count,
        RoutedTo = ProtoConverters.FromMemberRef(a.RoutedTo),
        EscalationLevel = a.EscalationLevel,
        AssignedTo = ProtoConverters.FromMemberRef(a.AssignedTo),
        AckedBy = ProtoConverters.FromMemberRef(a.AckedBy),
        AckedAt = ProtoConverters.Opt(a.HasAckedAt, a.AckedAt),
        ResolvedBy = ProtoConverters.FromMemberRef(a.ResolvedBy),
        ResolvedAt = ProtoConverters.Opt(a.HasResolvedAt, a.ResolvedAt),
        Note = a.Note,
        DedupeKey = a.DedupeKey,
    };

    private static BuildNodeRecord FromBuildNode(BuildNode n) => new()
    {
        Id = n.Id,
        Name = n.Name,
        Os = ProtoEnumName.Get(n.Os),
        Arch = n.Arch,
        Owner = ProtoConverters.FromMemberRef(n.Owner),
        State = ProtoEnumName.Get(n.State),
        Capabilities = ProtoConverters.ToStrings(n.Capabilities),
        Labels = ProtoConverters.ToStrings(n.Labels),
        PinnedKinds = n.PinnedKinds.Select(ProtoEnumName.Get).ToImmutableArray(),
        TrustedSigning = n.TrustedSigning,
        Overflow = n.Overflow,
        Enabled = n.Enabled,
        Resources = n.Resources is null
            ? null
            : new NodeResourcesState
            {
                CpuCores = n.Resources.CpuCores,
                MemBytes = n.Resources.MemBytes,
                DiskFreeBytes = n.Resources.DiskFreeBytes,
                DiskTotalBytes = n.Resources.DiskTotalBytes,
                Load1 = n.Resources.Load1,
                NodeTimeMs = n.Resources.NodeTimeMs,
            },
        LastSeenAt = ProtoConverters.Opt(n.HasLastSeenAt, n.LastSeenAt),
        Version = n.Version,
        CertNotAfter = ProtoConverters.Opt(n.HasCertNotAfter, n.CertNotAfter),
        RunningJobId = n.RunningJobId,
        Checks = n.Checks.Select(c => new NodeCheckState
        {
            Key = c.Key,
            State = ProtoEnumName.Get(c.State),
            DetailKey = c.DetailKey,
            Args = ProtoConverters.ToStringMap(c.Args),
            At = c.At,
        }).ToImmutableArray(),
        SetupStep = ProtoConverters.Opt(n.HasSetupStep, n.SetupStep),
        ClockSkewMs = ProtoConverters.Opt(n.HasClockSkewMs, n.ClockSkewMs),
        Health = ProtoConverters.ToStrings(n.Health),
        RegisteredBy = n.RegisteredBy,
        CreatedAt = n.CreatedAt,
        VersionRow = n.VersionRow,
    };

    private static TwoPersonRequestRecord FromTwoPerson(TwoPersonRequest tp) => new()
    {
        Id = tp.Id,
        Action = ProtoEnumName.Get(tp.Action),
        Target = tp.Target,
        Summary = tp.Summary,
        Initiator = ProtoConverters.FromMemberRef(tp.Initiator),
        InitiatedAt = tp.InitiatedAt,
        ExpiresAt = tp.ExpiresAt,
        NeedsSuperAdmin = tp.NeedsSuperAdmin,
        State = ProtoEnumName.Get(tp.State),
        Second = ProtoConverters.FromMemberRef(tp.Second),
        SecondAt = ProtoConverters.Opt(tp.HasSecondAt, tp.SecondAt),
        SoloDueAt = ProtoConverters.Opt(tp.HasSoloDueAt, tp.SoloDueAt),
        Result = tp.Result,
    };

    private static HandoverItemRecord FromHandoverItem(HandoverItem it) => new()
    {
        Id = it.Id,
        HandoverId = it.HandoverId,
        Kind = ProtoEnumName.Get(it.Kind),
        Ref = it.Ref,
        Summary = it.Summary,
        SuggestedTo = ProtoConverters.FromMemberRef(it.SuggestedTo),
        State = ProtoEnumName.Get(it.State),
        ResolvedTo = ProtoConverters.FromMemberRef(it.ResolvedTo),
        ResolvedBy = it.ResolvedBy,
        ResolvedAt = ProtoConverters.Opt(it.HasResolvedAt, it.ResolvedAt),
        Note = it.Note,
    };

    private static BackupTargetRecord FromBackupTarget(BackupTarget t) => new()
    {
        Id = t.Id,
        Name = t.Name,
        Kind = ProtoEnumName.Get(t.Kind),
        SecretSet = t.SecretSet,
        ExtraRecipients = ProtoConverters.ToStrings(t.ExtraRecipients),
        Enabled = t.Enabled,
        LastTest = ProtoConverters.FromTestResult(t.LastTest),
        LastBackupAt = ProtoConverters.Opt(t.HasLastBackupAt, t.LastBackupAt),
        LastRestoreTest = ProtoConverters.FromTestResult(t.LastRestoreTest),
        Version = t.Version,
    };

    private static CloudRunnerRecord FromCloudRunner(CloudRunner r) => new()
    {
        Id = r.Id,
        Name = r.Name,
        Provider = ProtoEnumName.Get(r.Provider),
        Repository = r.Repository,
        Labels = ProtoConverters.ToStrings(r.Labels),
        SecretSet = r.SecretSet,
        CostPerMinuteNote = r.CostPerMinuteNote,
        SpendCapMicro = ProtoConverters.Opt(r.HasSpendCapMicro, r.SpendCapMicro),
        SpendMonthMicro = r.SpendMonthMicro,
        Enabled = r.Enabled,
        LastTest = ProtoConverters.FromTestResult(r.LastTest),
        Version = r.Version,
    };

    private static WindowsSigningProviderRecord FromWindowsSigningProvider(WindowsSigningProvider p) => new()
    {
        Provider = ProtoEnumName.Get(p.Provider),
        LabelKey = p.LabelKey,
        PublisherSubject = p.PublisherSubject,
        CertExpiresAt = ProtoConverters.Opt(p.HasCertExpiresAt, p.CertExpiresAt),
        LastTest = ProtoConverters.FromTestResult(p.LastTest),
        Config = p.Config is null
            ? null
            : new WindowsSigningConfigState
            {
                PfxDevinfoPath = p.Config.PfxDevinfoPath,
                Thumbprint = p.Config.Thumbprint,
                TimestampUrl = p.Config.TimestampUrl,
                ExternalEndpoint = p.Config.ExternalEndpoint,
                ExternalSecretRef = p.Config.ExternalSecretRef,
            },
        Version = p.Version,
    };

    private static DeveloperAccountRecord FromDeveloperAccount(DeveloperAccount a) => new()
    {
        Id = a.Id,
        Platform = ProtoEnumName.Get(a.Platform),
        AccountKey = a.AccountKey,
        Status = ProtoEnumName.Get(a.Status),
        LastCheck = ProtoConverters.FromTestResult(a.LastCheck),
        ConfirmedBy = ProtoConverters.FromMemberRef(a.ConfirmedBy),
        ConfirmedAt = ProtoConverters.Opt(a.HasConfirmedAt, a.ConfirmedAt),
        Version = a.Version,
    };

    private static DevinfoRemoteRecord FromDevinfoRemote(DevinfoRemote r) => new()
    {
        Url = r.Url,
        AuthKind = ProtoEnumName.Get(r.AuthKind),
        SecretSet = r.SecretSet,
        SshPublicKey = r.SshPublicKey,
        HostKeyFingerprint = r.HostKeyFingerprint,
        TeamMirror = r.TeamMirror is null
            ? null
            : new TeamMirrorState
            {
                Enabled = r.TeamMirror.Enabled,
                Org = r.TeamMirror.Org,
                Team = r.TeamMirror.Team,
            },
        DriftLines = ProtoConverters.ToStrings(r.DriftLines),
        DriftReportedAt = ProtoConverters.Opt(r.HasDriftReportedAt, r.DriftReportedAt),
        LastTest = ProtoConverters.FromTestResult(r.LastTest),
        Version = r.Version,
    };

    private static ChecklistRunRecord FromChecklistRun(ChecklistRun r) => new()
    {
        Id = r.Id,
        Kind = ProtoEnumName.Get(r.Kind),
        Subject = r.Subject,
        StartedBy = ProtoConverters.FromMemberRef(r.StartedBy),
        StartedAt = r.StartedAt,
        Status = ProtoEnumName.Get(r.Status),
        EndedAt = ProtoConverters.Opt(r.HasEndedAt, r.EndedAt),
        Steps = r.Steps.Select(st => new ChecklistStepRecord
        {
            RunId = st.RunId,
            Index = st.Index,
            Key = st.Key,
            Status = ProtoEnumName.Get(st.Status),
            DescriptionKey = st.DescriptionKey,
            Links = st.Links.Select(l => new ChecklistLinkState { TitleKey = l.TitleKey, Url = l.Url }).ToImmutableArray(),
            Command = st.Command,
            Detail = st.Detail,
            AutoDetected = st.AutoDetected,
            Required = st.Required,
            UpdatedAt = ProtoConverters.Opt(st.HasUpdatedAt, st.UpdatedAt),
        }).ToImmutableArray(),
    };
}
