// Canonical pure immutable reducer for topic `project:<id>` (matching backend/internal/stream/reducers/project.go)
// plus BoardReducer projection for Kanban columns & sync conflicts.

using System.Collections.Immutable;
using System.Text.Json.Serialization;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;

namespace GuildHall.Core.State.Reducers;

/// <summary>Canonical immutable reducer state for topic <c>project:&lt;id&gt;</c>.</summary>
public sealed record ProjectState : ITopicState
{
    [JsonPropertyName("topic")] public string Topic { get; init; } = string.Empty;
    [JsonPropertyName("last_seq")] public long LastSeq { get; init; }
    [JsonPropertyName("has_snapshot")] public bool HasSnapshot { get; init; }
    [JsonPropertyName("needs_resync")] public bool NeedsResync { get; init; }
    [JsonPropertyName("resync_reason")] public string ResyncReason { get; init; } = string.Empty;
    [JsonPropertyName("resync_from_seq")] public long ResyncFromSeq { get; init; }
    [JsonPropertyName("last_outcome")] public string LastOutcome { get; init; } = ReducerOutcome.None;

    [JsonPropertyName("project")] public ProjectRecord? Project { get; init; }
    [JsonPropertyName("threads")] public ImmutableArray<ThreadRecord> Threads { get; init; } = ImmutableArray<ThreadRecord>.Empty;
    [JsonPropertyName("backlog")] public ImmutableArray<BacklogItemRecord> Backlog { get; init; } = ImmutableArray<BacklogItemRecord>.Empty;
    [JsonPropertyName("daily_log")] public ImmutableArray<DailyLogEntryRecord> DailyLog { get; init; } = ImmutableArray<DailyLogEntryRecord>.Empty;
    [JsonPropertyName("metadata_only")] public bool MetadataOnly { get; init; }

    public static ProjectState Initial(string topic) => new() { Topic = topic };

    internal ProjectState WithBase(BaseState b) => this with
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

/// <summary>Pure immutable reducer for <c>project:&lt;id&gt;</c> topics.</summary>
public static class ProjectReducer
{
    public static ProjectState Reduce(ProjectState prev, ServerFrame? frame)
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
            ServerFrame.FrameOneofCase.Resync => prev.WithBase(ReducerGate.ApplyResync(((ITopicState)prev).ProtocolBase, frame.Resync, TopicKind.Project)),
            _ => prev with { LastOutcome = ReducerOutcome.Ignored },
        };
    }

    internal static ProjectRecord? FromProject(Project? p) => p is null
        ? null
        : new ProjectRecord
        {
            Id = p.Id,
            OrganizationId = p.OrganizationId,
            Name = p.Name,
            Stage = p.Stage,
            DefaultBackend = p.DefaultBackend,
            FeishuGroupId = p.FeishuGroupId,
            FeishuBaseApp = p.FeishuBaseApp,
            RepositoryIds = ProtoConverters.ToStrings(p.RepositoryIds),
            CreatedAt = p.CreatedAt,
            Version = p.Version,
            DepartmentId = p.DepartmentId,
        };

    internal static BoardCardState? FromBoardCard(BoardCard? c) => c is null
        ? null
        : new BoardCardState
        {
            BacklogItemId = c.BacklogItemId,
            Column = c.Column,
            SortKey = c.SortKey,
            Version = c.Version,
        };

    internal static BacklogItemRecord FromBacklogItem(BacklogItem? b) => b is null
        ? new BacklogItemRecord()
        : new BacklogItemRecord
        {
            Id = b.Id,
            ProjectId = b.ProjectId,
            Key = b.Key,
            Title = b.Title,
            FieldsJson = b.FieldsJson,
            Version = b.Version,
            FeishuRecordId = b.FeishuRecordId,
            SyncState = ProtoEnumName.Get(b.SyncState),
            Conflicts = b.Conflicts.Select(c => new SyncConflictState
            {
                Field = c.Field,
                LocalJson = c.LocalJson,
                RemoteJson = c.RemoteJson,
                BaseJson = c.BaseJson,
            }).ToImmutableArray(),
            UpdatedBy = b.UpdatedBy,
            UpdatedAt = b.UpdatedAt,
            Card = FromBoardCard(b.Card),
        };

    internal static DailyLogEntryRecord FromDailyLog(DailyLogEntry? e) => e is null
        ? new DailyLogEntryRecord()
        : new DailyLogEntryRecord
        {
            Id = e.Id,
            ProjectId = e.ProjectId,
            Day = e.Day,
            Kind = e.Kind,
            Ref = e.Ref,
            Body = e.Body,
            At = e.At,
        };

    private static ProjectState ReduceSnapshot(ProjectState prev, Snapshot? snap)
    {
        if (snap is null || !ReducerGate.CheckTopicMatch(prev.Topic, snap.Topic, TopicKind.Project))
        {
            return prev with { LastOutcome = ReducerOutcome.IgnoredTopic };
        }

        if (snap.StateCase != Snapshot.StateOneofCase.Project || snap.Project is null)
        {
            return prev with { LastOutcome = ReducerOutcome.Ignored };
        }

        var data = snap.Project;
        return ProjectState.Initial(snap.Topic).WithBase(ReducerGate.ResetForSnapshot(snap.Topic, snap.Seq)) with
        {
            Project = FromProject(data.Project),
            MetadataOnly = data.MetadataOnly,
            Threads = data.Threads.Select(ProtoConverters.FromThread).Where(static t => t is not null).Cast<ThreadRecord>().ToImmutableArray(),
            Backlog = data.Backlog.Select(FromBacklogItem).ToImmutableArray(),
            DailyLog = data.DailyLog.Select(FromDailyLog).ToImmutableArray(),
        };
    }

    private static ProjectState ReduceEvent(ProjectState prev, Event ev)
    {
        var (proceed, nextBase) = ReducerGate.EvaluateEvent(((ITopicState)prev).ProtocolBase, ev, TopicKind.Project);
        var next = prev.WithBase(nextBase);
        if (!proceed)
        {
            return next;
        }

        switch (ev.PayloadCase)
        {
            case Event.PayloadOneofCase.ThreadUpdated:
                if (ev.ThreadUpdated?.Thread is not null)
                {
                    var t = ProtoConverters.FromThread(ev.ThreadUpdated.Thread)!;
                    next = next with { Threads = ProtoConverters.Upsert(next.Threads, t, x => x.Id == t.Id) };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.ThreadRenamed:
                if (ev.ThreadRenamed?.Thread is not null)
                {
                    var t = ProtoConverters.FromThread(ev.ThreadRenamed.Thread)!;
                    next = next with { Threads = ProtoConverters.Upsert(next.Threads, t, x => x.Id == t.Id) };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.ThreadStatus:
                if (ev.ThreadStatus?.Thread is not null)
                {
                    var t = ProtoConverters.FromThread(ev.ThreadStatus.Thread)!;
                    next = next with { Threads = ProtoConverters.Upsert(next.Threads, t, x => x.Id == t.Id) };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.ThreadMovedToProject:
                if (ev.ThreadMovedToProject?.Thread is not null)
                {
                    var t = ProtoConverters.FromThread(ev.ThreadMovedToProject.Thread)!;
                    if (next.Project is not null && !string.Equals(t.ProjectId, next.Project.Id, StringComparison.Ordinal))
                    {
                        next = next with { Threads = ProtoConverters.RemoveWhere(next.Threads, x => x.Id == t.Id) };
                    }
                    else
                    {
                        next = next with { Threads = ProtoConverters.Upsert(next.Threads, t, x => x.Id == t.Id) };
                    }
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.BacklogUpdated:
                if (ev.BacklogUpdated?.Item is not null)
                {
                    var rec = FromBacklogItem(ev.BacklogUpdated.Item);
                    next = next with { Backlog = ProtoConverters.Upsert(next.Backlog, rec, x => x.Id == rec.Id) };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.BoardCardMoved:
                if (ev.BoardCardMoved?.Card is not null)
                {
                    var card = FromBoardCard(ev.BoardCardMoved.Card)!;
                    var backlog = next.Backlog;
                    for (var i = 0; i < backlog.Length; i++)
                    {
                        if (backlog[i].Id == card.BacklogItemId)
                        {
                            backlog = backlog.SetItem(i, backlog[i] with { Card = card });
                            break;
                        }
                    }

                    next = next with { Backlog = backlog };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.DailylogAdded:
                if (ev.DailylogAdded?.Entry is not null)
                {
                    var rec = FromDailyLog(ev.DailylogAdded.Entry);
                    next = next with { DailyLog = ProtoConverters.Upsert(next.DailyLog, rec, x => x.Id == rec.Id) };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            default:
                return next with { LastOutcome = ReducerOutcome.UnknownEvent };
        }
    }
}

/// <summary>Projected Kanban board slice derived purely from <see cref="ProjectState"/> (P22 Board).</summary>
public sealed record BoardState(
    string ProjectId,
    ImmutableDictionary<string, ImmutableArray<BacklogItemRecord>> Columns,
    ImmutableArray<BacklogItemRecord> ConflictedItems);

/// <summary>Pure board view reducer/projector over <c>project:&lt;id&gt;</c> stream frames.</summary>
public static class BoardReducer
{
    public static BoardState Project(ProjectState projectState)
    {
        var grouped = new Dictionary<string, List<BacklogItemRecord>>(StringComparer.Ordinal);
        var conflicts = ImmutableArray.CreateBuilder<BacklogItemRecord>();

        foreach (var item in projectState.Backlog)
        {
            var col = item.Card?.Column;
            if (string.IsNullOrEmpty(col))
            {
                col = "backlog";
            }

            if (!grouped.TryGetValue(col, out var list))
            {
                list = new List<BacklogItemRecord>();
                grouped[col] = list;
            }

            list.Add(item);
            if (!item.Conflicts.IsEmpty)
            {
                conflicts.Add(item);
            }
        }

        var cols = grouped.ToImmutableDictionary(
            static kv => kv.Key,
            static kv => kv.Value
                .OrderBy(static i => i.Card?.SortKey ?? string.Empty, StringComparer.Ordinal)
                .ThenBy(static i => i.Id, StringComparer.Ordinal)
                .ToImmutableArray(),
            StringComparer.Ordinal);

        return new BoardState(projectState.Project?.Id ?? string.Empty, cols, conflicts.ToImmutable());
    }

    public static (ProjectState Project, BoardState Board) Reduce(ProjectState prev, ServerFrame? frame)
    {
        var next = ProjectReducer.Reduce(prev, frame);
        return (next, Project(next));
    }
}
