// Canonical pure immutable reducer for topic `buildq` (matching backend/internal/stream/reducers/buildq.go).

using System.Collections.Immutable;
using System.Text.Json.Serialization;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;

namespace GuildHall.Core.State.Reducers;

/// <summary>Canonical immutable reducer state for topic <c>buildq</c>.</summary>
public sealed record BuildqState : ITopicState
{
    [JsonPropertyName("topic")] public string Topic { get; init; } = "buildq";
    [JsonPropertyName("last_seq")] public long LastSeq { get; init; }
    [JsonPropertyName("has_snapshot")] public bool HasSnapshot { get; init; }
    [JsonPropertyName("needs_resync")] public bool NeedsResync { get; init; }
    [JsonPropertyName("resync_reason")] public string ResyncReason { get; init; } = string.Empty;
    [JsonPropertyName("resync_from_seq")] public long ResyncFromSeq { get; init; }
    [JsonPropertyName("last_outcome")] public string LastOutcome { get; init; } = ReducerOutcome.None;

    [JsonPropertyName("jobs")] public ImmutableArray<BuildJobRecord> Jobs { get; init; } = ImmutableArray<BuildJobRecord>.Empty;
    [JsonPropertyName("status")] public QueueStatusState? Status { get; init; }

    public static BuildqState Initial() => new() { Topic = "buildq" };

    internal BuildqState WithBase(BaseState b) => this with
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

/// <summary>Pure immutable reducer for topic <c>buildq</c>.</summary>
public static class BuildQueueReducer
{
    public static BuildqState Reduce(BuildqState prev, ServerFrame? frame)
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
            ServerFrame.FrameOneofCase.Resync => prev.WithBase(ReducerGate.ApplyResync(((ITopicState)prev).ProtocolBase, frame.Resync, TopicKind.Buildq)),
            _ => prev with { LastOutcome = ReducerOutcome.Ignored },
        };
    }

    private static BuildqState ReduceSnapshot(BuildqState prev, Snapshot? snap)
    {
        if (snap is null || !ReducerGate.CheckTopicMatch(prev.Topic, snap.Topic, TopicKind.Buildq))
        {
            return prev with { LastOutcome = ReducerOutcome.IgnoredTopic };
        }

        if (snap.StateCase != Snapshot.StateOneofCase.Buildq || snap.Buildq is null)
        {
            return prev with { LastOutcome = ReducerOutcome.Ignored };
        }

        var data = snap.Buildq;
        return BuildqState.Initial().WithBase(ReducerGate.ResetForSnapshot(snap.Topic, snap.Seq)) with
        {
            Jobs = data.Jobs.Select(ProtoConverters.FromBuildJob).ToImmutableArray(),
            Status = ProtoConverters.FromQueueStatus(data.Status),
        };
    }

    private static int CountActiveQueuedJobs(ImmutableArray<BuildJobRecord> jobs)
    {
        var queued = ProtoEnumName.Get(JobState.Queued);
        var held = ProtoEnumName.Get(JobState.Held);
        var preparing = ProtoEnumName.Get(JobState.Preparing);
        var count = 0;
        foreach (var j in jobs)
        {
            if (j.State == queued || j.State == held || j.State == preparing)
            {
                count++;
            }
        }

        return count;
    }

    private static BuildqState ReduceEvent(BuildqState prev, Event ev)
    {
        var (proceed, nextBase) = ReducerGate.EvaluateEvent(((ITopicState)prev).ProtocolBase, ev, TopicKind.Buildq);
        var next = prev.WithBase(nextBase);
        if (!proceed)
        {
            return next;
        }

        switch (ev.PayloadCase)
        {
            case Event.PayloadOneofCase.BuildqChanged:
                if (ev.BuildqChanged is not null)
                {
                    next = next with
                    {
                        Jobs = ev.BuildqChanged.Jobs.Select(ProtoConverters.FromBuildJob).ToImmutableArray(),
                        Status = ev.BuildqChanged.Status is not null
                            ? ProtoConverters.FromQueueStatus(ev.BuildqChanged.Status)
                            : next.Status,
                    };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.BuildJobRouted:
                if (ev.BuildJobRouted is not null)
                {
                    var jobs = next.Jobs;
                    for (var i = 0; i < jobs.Length; i++)
                    {
                        if (jobs[i].Id == ev.BuildJobRouted.JobId)
                        {
                            jobs = jobs.SetItem(i, ProtoConverters.ApplyBuildJobRouted(jobs[i], ev.BuildJobRouted));
                            break;
                        }
                    }

                    next = next with { Jobs = jobs };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.BuildJobManualWindow:
                if (ev.BuildJobManualWindow is not null)
                {
                    var status = (next.Status ?? new QueueStatusState()) with
                    {
                        ManualWindow = ProtoConverters.FromManualWindow(ev.BuildJobManualWindow.ManualWindow),
                    };
                    next = next with { Status = status };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.BuildJobQueued:
                if (ev.BuildJobQueued is not null)
                {
                    var existing = ev.BuildJobQueued.Job is not null ? next.Jobs.FirstOrDefault(j => j.Id == ev.BuildJobQueued.Job.Id) : null;
                    var rec = ProtoConverters.ApplyBuildJobPayload(existing, ev.BuildJobQueued, "build.job.queued");
                    var jobs = ProtoConverters.Upsert(next.Jobs, rec, j => j.Id == rec.Id);
                    var status = (next.Status ?? new QueueStatusState()) with { Length = CountActiveQueuedJobs(jobs) };
                    next = next with { Jobs = jobs, Status = status };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.BuildJobPosition:
                if (ev.BuildJobPosition is not null)
                {
                    var existing = ev.BuildJobPosition.Job is not null ? next.Jobs.FirstOrDefault(j => j.Id == ev.BuildJobPosition.Job.Id) : null;
                    var rec = ProtoConverters.ApplyBuildJobPayload(existing, ev.BuildJobPosition, "build.job.position");
                    var jobs = ProtoConverters.Upsert(next.Jobs, rec, j => j.Id == rec.Id);
                    var status = (next.Status ?? new QueueStatusState()) with { Length = CountActiveQueuedJobs(jobs) };
                    next = next with { Jobs = jobs, Status = status };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.BuildJobStarted:
                if (ev.BuildJobStarted is not null)
                {
                    var existing = ev.BuildJobStarted.Job is not null ? next.Jobs.FirstOrDefault(j => j.Id == ev.BuildJobStarted.Job.Id) : null;
                    var rec = ProtoConverters.ApplyBuildJobPayload(existing, ev.BuildJobStarted, "build.job.started");
                    var jobs = ProtoConverters.Upsert(next.Jobs, rec, j => j.Id == rec.Id);
                    var status = (next.Status ?? new QueueStatusState()) with
                    {
                        RunningJobId = rec.Id,
                        Length = CountActiveQueuedJobs(jobs),
                    };
                    next = next with { Jobs = jobs, Status = status };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.BuildJobProgress:
                if (ev.BuildJobProgress is not null)
                {
                    var existing = ev.BuildJobProgress.Job is not null ? next.Jobs.FirstOrDefault(j => j.Id == ev.BuildJobProgress.Job.Id) : null;
                    var rec = ProtoConverters.ApplyBuildJobPayload(existing, ev.BuildJobProgress, "build.job.progress");
                    next = next with { Jobs = ProtoConverters.Upsert(next.Jobs, rec, j => j.Id == rec.Id) };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.BuildJobEnded:
                if (ev.BuildJobEnded is not null)
                {
                    var existing = ev.BuildJobEnded.Job is not null ? next.Jobs.FirstOrDefault(j => j.Id == ev.BuildJobEnded.Job.Id) : null;
                    var rec = ProtoConverters.ApplyBuildJobPayload(existing, ev.BuildJobEnded, "build.job.ended");
                    var jobs = ProtoConverters.Upsert(next.Jobs, rec, j => j.Id == rec.Id);
                    var status = next.Status ?? new QueueStatusState();
                    status = status with
                    {
                        RunningJobId = status.RunningJobId == rec.Id ? string.Empty : status.RunningJobId,
                        Length = CountActiveQueuedJobs(jobs),
                    };
                    next = next with { Jobs = jobs, Status = status };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            default:
                return next with { LastOutcome = ReducerOutcome.UnknownEvent };
        }
    }
}
