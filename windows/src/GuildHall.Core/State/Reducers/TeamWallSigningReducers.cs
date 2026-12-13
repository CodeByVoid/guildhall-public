// Canonical pure immutable reducers for topics `team`, `wall`, and `signing`
// (matching backend/internal/stream/reducers/{team,wall,signing}.go).

using System.Collections.Immutable;
using System.Text.Json.Serialization;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;

namespace GuildHall.Core.State.Reducers;

// ---- Team Topic ----

public sealed record TeamState : ITopicState
{
    [JsonPropertyName("topic")] public string Topic { get; init; } = "team";
    [JsonPropertyName("last_seq")] public long LastSeq { get; init; }
    [JsonPropertyName("has_snapshot")] public bool HasSnapshot { get; init; }
    [JsonPropertyName("needs_resync")] public bool NeedsResync { get; init; }
    [JsonPropertyName("resync_reason")] public string ResyncReason { get; init; } = string.Empty;
    [JsonPropertyName("resync_from_seq")] public long ResyncFromSeq { get; init; }
    [JsonPropertyName("last_outcome")] public string LastOutcome { get; init; } = ReducerOutcome.None;

    [JsonPropertyName("date")] public string Date { get; init; } = string.Empty;
    [JsonPropertyName("member_ids")] public ImmutableArray<string> MemberIds { get; init; } = ImmutableArray<string>.Empty;
    [JsonPropertyName("active_now")] public int ActiveNow { get; init; }
    [JsonPropertyName("turns_today")] public int TurnsToday { get; init; }
    [JsonPropertyName("jobs_today")] public int JobsToday { get; init; }
    [JsonPropertyName("needs_refresh")] public bool NeedsRefresh { get; init; }

    public static TeamState Initial() => new() { Topic = "team" };

    internal TeamState WithBase(BaseState b) => this with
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

public static class TeamReducer
{
    public static TeamState Reduce(TeamState prev, ServerFrame? frame)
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
            ServerFrame.FrameOneofCase.Resync => prev.WithBase(ReducerGate.ApplyResync(((ITopicState)prev).ProtocolBase, frame.Resync, TopicKind.Team)),
            _ => prev with { LastOutcome = ReducerOutcome.Ignored },
        };
    }

    private static TeamState ReduceSnapshot(TeamState prev, Snapshot? snap)
    {
        if (snap is null || !ReducerGate.CheckTopicMatch(prev.Topic, snap.Topic, TopicKind.Team))
        {
            return prev with { LastOutcome = ReducerOutcome.IgnoredTopic };
        }

        if (snap.StateCase != Snapshot.StateOneofCase.Team || snap.Team is null)
        {
            return prev with { LastOutcome = ReducerOutcome.Ignored };
        }

        var data = snap.Team;
        return TeamState.Initial().WithBase(ReducerGate.ResetForSnapshot(snap.Topic, snap.Seq)) with
        {
            Date = data.Date,
            MemberIds = ProtoConverters.ToStrings(data.MemberIds),
            ActiveNow = data.ActiveNow,
            TurnsToday = data.TurnsToday,
            JobsToday = data.JobsToday,
            NeedsRefresh = false,
        };
    }

    private static TeamState ReduceEvent(TeamState prev, Event ev)
    {
        var (proceed, nextBase) = ReducerGate.EvaluateEvent(((ITopicState)prev).ProtocolBase, ev, TopicKind.Team);
        var next = prev.WithBase(nextBase);
        if (!proceed)
        {
            return next;
        }

        if (ev.PayloadCase == Event.PayloadOneofCase.TeamChanged)
        {
            return next with
            {
                Date = ev.TeamChanged is not null && !string.IsNullOrEmpty(ev.TeamChanged.Date)
                    ? ev.TeamChanged.Date
                    : next.Date,
                NeedsRefresh = true,
                LastOutcome = ReducerOutcome.Applied,
            };
        }

        return next with { LastOutcome = ReducerOutcome.UnknownEvent };
    }
}

// ---- Wall Topic ----

public sealed record WallState : ITopicState
{
    [JsonPropertyName("topic")] public string Topic { get; init; } = "wall";
    [JsonPropertyName("last_seq")] public long LastSeq { get; init; }
    [JsonPropertyName("has_snapshot")] public bool HasSnapshot { get; init; }
    [JsonPropertyName("needs_resync")] public bool NeedsResync { get; init; }
    [JsonPropertyName("resync_reason")] public string ResyncReason { get; init; } = string.Empty;
    [JsonPropertyName("resync_from_seq")] public long ResyncFromSeq { get; init; }
    [JsonPropertyName("last_outcome")] public string LastOutcome { get; init; } = ReducerOutcome.None;

    [JsonPropertyName("mode")] public string Mode { get; init; } = string.Empty;
    [JsonPropertyName("scope")] public string Scope { get; init; } = string.Empty;
    [JsonPropertyName("threads")] public ImmutableArray<WallThreadState> Threads { get; init; } = ImmutableArray<WallThreadState>.Empty;
    [JsonPropertyName("queue")] public WallQueueState? Queue { get; init; }
    [JsonPropertyName("projects")] public ImmutableArray<WallProjectState> Projects { get; init; } = ImmutableArray<WallProjectState>.Empty;
    [JsonPropertyName("generated_at")] public long GeneratedAt { get; init; }
    [JsonPropertyName("language")] public string Language { get; init; } = string.Empty;

    public static WallState Initial() => new() { Topic = "wall" };

    internal WallState WithBase(BaseState b) => this with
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

public static class WallReducer
{
    public static WallState Reduce(WallState prev, ServerFrame? frame)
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
            ServerFrame.FrameOneofCase.Resync => prev.WithBase(ReducerGate.ApplyResync(((ITopicState)prev).ProtocolBase, frame.Resync, TopicKind.Wall)),
            _ => prev with { LastOutcome = ReducerOutcome.Ignored },
        };
    }

    private static WallState ApplyPayload(WallState state, WallSnapshot? data)
    {
        if (data is null)
        {
            return state;
        }

        // R51: WALL_MODE_FULL is the default mode.
        var mode = data.Mode == WallMode.Unspecified ? WallMode.Full : data.Mode;
        var isFull = mode == WallMode.Full;
        var isAmbient = mode == WallMode.Ambient;

        var threads = data.Threads.Select(t => new WallThreadState
        {
            ThreadId = t.ThreadId,
            ProjectId = t.ProjectId,
            Title = isAmbient ? string.Empty : t.Title,
            Status = t.Status,
            ActiveMemberNames = ProtoConverters.ToStrings(t.ActiveMemberNames),
            Recent = isFull
                ? t.Recent.Select(l => new WallLineState
                {
                    SenderName = l.SenderName,
                    Text = l.Text,
                    At = l.At,
                    IsAgent = l.IsAgent,
                }).ToImmutableArray()
                : ImmutableArray<WallLineState>.Empty,
            UpdatedAt = t.UpdatedAt,
        }).ToImmutableArray();

        WallQueueState? queue = data.Queue is null
            ? null
            : new WallQueueState
            {
                Length = data.Queue.Length,
                RunningJobId = data.Queue.RunningJobId,
                RunningTitle = data.Queue.RunningTitle,
                RunningRouteLabel = data.Queue.RunningRouteLabel,
                LogTail = isFull ? ProtoConverters.ToStrings(data.Queue.LogTail) : ImmutableArray<string>.Empty,
                HeavyWindowStart = data.Queue.HeavyWindowStart,
                HeavyWindowEnd = data.Queue.HeavyWindowEnd,
                HeavyWindowActive = data.Queue.HeavyWindowActive,
                RunNowByName = data.Queue.RunNowByName,
                RunNowAt = ProtoConverters.Opt(data.Queue.HasRunNowAt, data.Queue.RunNowAt),
            };

        var projects = data.Projects.Select(p => new WallProjectState
        {
            ProjectId = p.ProjectId,
            Name = p.Name,
            Stage = p.Stage,
            OpenThreads = p.OpenThreads,
            RunningTurns = p.RunningTurns,
        }).ToImmutableArray();

        return state with
        {
            Mode = ProtoEnumName.Get(mode),
            Scope = data.Scope,
            GeneratedAt = data.GeneratedAt,
            Language = data.Language,
            Threads = threads,
            Queue = queue,
            Projects = projects,
        };
    }

    private static WallState ReduceSnapshot(WallState prev, Snapshot? snap)
    {
        if (snap is null || !ReducerGate.CheckTopicMatch(prev.Topic, snap.Topic, TopicKind.Wall))
        {
            return prev with { LastOutcome = ReducerOutcome.IgnoredTopic };
        }

        if (snap.StateCase != Snapshot.StateOneofCase.Wall || snap.Wall is null)
        {
            return prev with { LastOutcome = ReducerOutcome.Ignored };
        }

        var next = WallState.Initial().WithBase(ReducerGate.ResetForSnapshot(snap.Topic, snap.Seq));
        return ApplyPayload(next, snap.Wall);
    }

    private static WallState ReduceEvent(WallState prev, Event ev)
    {
        var (proceed, nextBase) = ReducerGate.EvaluateEvent(((ITopicState)prev).ProtocolBase, ev, TopicKind.Wall);
        var next = prev.WithBase(nextBase);
        if (!proceed)
        {
            return next;
        }

        if (ev.PayloadCase == Event.PayloadOneofCase.WallUpdated)
        {
            return ApplyPayload(next, ev.WallUpdated) with { LastOutcome = ReducerOutcome.Applied };
        }

        return next with { LastOutcome = ReducerOutcome.UnknownEvent };
    }
}

// ---- Signing Topic ----

public sealed record SigningState : ITopicState
{
    [JsonPropertyName("topic")] public string Topic { get; init; } = "signing";
    [JsonPropertyName("last_seq")] public long LastSeq { get; init; }
    [JsonPropertyName("has_snapshot")] public bool HasSnapshot { get; init; }
    [JsonPropertyName("needs_resync")] public bool NeedsResync { get; init; }
    [JsonPropertyName("resync_reason")] public string ResyncReason { get; init; } = string.Empty;
    [JsonPropertyName("resync_from_seq")] public long ResyncFromSeq { get; init; }
    [JsonPropertyName("last_outcome")] public string LastOutcome { get; init; } = ReducerOutcome.None;

    [JsonPropertyName("pin")] public DevinfoPinRecord? Pin { get; init; }
    [JsonPropertyName("expiries")] public ImmutableArray<CredentialExpiryRecord> Expiries { get; init; } = ImmutableArray<CredentialExpiryRecord>.Empty;
    [JsonPropertyName("recent_events")] public ImmutableArray<SigningEventRecord> RecentEvents { get; init; } = ImmutableArray<SigningEventRecord>.Empty;

    public static SigningState Initial() => new() { Topic = "signing" };

    internal SigningState WithBase(BaseState b) => this with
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

public static class SigningReducer
{
    public static SigningState Reduce(SigningState prev, ServerFrame? frame)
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
            ServerFrame.FrameOneofCase.Resync => prev.WithBase(ReducerGate.ApplyResync(((ITopicState)prev).ProtocolBase, frame.Resync, TopicKind.Signing)),
            _ => prev with { LastOutcome = ReducerOutcome.Ignored },
        };
    }

    private static DevinfoPinRecord? FromPin(DevinfoPin? p) => p is null
        ? null
        : new DevinfoPinRecord
        {
            CommitSha = p.CommitSha,
            PinnedBy = ProtoConverters.FromMemberRef(p.PinnedBy),
            PinnedAt = p.PinnedAt,
            VerifyJobId = p.VerifyJobId,
        };

    private static CredentialExpiryRecord FromExpiry(CredentialExpiry c) => new()
    {
        Id = c.Id,
        Kind = c.Kind,
        Path = c.Path,
        AppKey = c.AppKey,
        Platform = ProtoEnumName.Get(c.Platform),
        ExpiresAt = ProtoConverters.Opt(c.HasExpiresAt, c.ExpiresAt),
        Level = ProtoEnumName.Get(c.Level),
    };

    private static SigningEventRecord FromSigningEvent(SigningEvent e) => new()
    {
        Id = e.Id,
        JobId = e.JobId,
        Initiator = ProtoConverters.FromMemberRef(e.Initiator),
        CommitSha = e.CommitSha,
        Files = ProtoConverters.ToStrings(e.Files),
        Purpose = e.Purpose,
        Result = e.Result,
        At = e.At,
    };

    private static SigningState ReduceSnapshot(SigningState prev, Snapshot? snap)
    {
        if (snap is null || !ReducerGate.CheckTopicMatch(prev.Topic, snap.Topic, TopicKind.Signing))
        {
            return prev with { LastOutcome = ReducerOutcome.IgnoredTopic };
        }

        if (snap.StateCase != Snapshot.StateOneofCase.Signing || snap.Signing is null)
        {
            return prev with { LastOutcome = ReducerOutcome.Ignored };
        }

        var data = snap.Signing;
        return SigningState.Initial().WithBase(ReducerGate.ResetForSnapshot(snap.Topic, snap.Seq)) with
        {
            Pin = FromPin(data.Pin),
            Expiries = data.Expiries.Select(FromExpiry).ToImmutableArray(),
            RecentEvents = data.RecentEvents.Select(FromSigningEvent).ToImmutableArray(),
        };
    }

    private static SigningState ReduceEvent(SigningState prev, Event ev)
    {
        var (proceed, nextBase) = ReducerGate.EvaluateEvent(((ITopicState)prev).ProtocolBase, ev, TopicKind.Signing);
        var next = prev.WithBase(nextBase);
        if (!proceed)
        {
            return next;
        }

        switch (ev.PayloadCase)
        {
            case Event.PayloadOneofCase.SigningEvent:
                if (ev.SigningEvent?.Event is not null)
                {
                    var rec = FromSigningEvent(ev.SigningEvent.Event);
                    next = next with { RecentEvents = ProtoConverters.Upsert(next.RecentEvents, rec, x => x.Id == rec.Id) };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.SigningExpiryAlert:
                if (ev.SigningExpiryAlert?.Credential is not null)
                {
                    var rec = FromExpiry(ev.SigningExpiryAlert.Credential);
                    next = next with { Expiries = ProtoConverters.Upsert(next.Expiries, rec, x => x.Id == rec.Id) };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            default:
                return next with { LastOutcome = ReducerOutcome.UnknownEvent };
        }
    }
}
