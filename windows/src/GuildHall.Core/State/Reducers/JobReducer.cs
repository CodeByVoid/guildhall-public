// Canonical pure immutable reducer for topic `job:<id>` (matching backend/internal/stream/reducers/job.go).

using System.Text.Json.Serialization;
using GuildHall.Core.Gen.V1;

namespace GuildHall.Core.State.Reducers;

/// <summary>Canonical immutable reducer state for topic <c>job:&lt;id&gt;</c>.</summary>
public sealed record JobTopicState : ITopicState
{
    [JsonPropertyName("topic")] public string Topic { get; init; } = string.Empty;
    [JsonPropertyName("last_seq")] public long LastSeq { get; init; }
    [JsonPropertyName("has_snapshot")] public bool HasSnapshot { get; init; }
    [JsonPropertyName("needs_resync")] public bool NeedsResync { get; init; }
    [JsonPropertyName("resync_reason")] public string ResyncReason { get; init; } = string.Empty;
    [JsonPropertyName("resync_from_seq")] public long ResyncFromSeq { get; init; }
    [JsonPropertyName("last_outcome")] public string LastOutcome { get; init; } = ReducerOutcome.None;

    [JsonPropertyName("job")] public BuildJobRecord? Job { get; init; }
    [JsonPropertyName("log_tail_base64")] public string LogTailBase64 { get; init; } = string.Empty;
    [JsonPropertyName("log_offset")] public long LogOffset { get; init; }
    [JsonPropertyName("log_next_offset")] public long LogNextOffset { get; init; }

    public static JobTopicState Initial(string topic) => new() { Topic = topic };

    internal JobTopicState WithBase(BaseState b) => this with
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

/// <summary>Pure immutable reducer for <c>job:&lt;id&gt;</c> topics.</summary>
public static class JobReducer
{
    public static JobTopicState Reduce(JobTopicState prev, ServerFrame? frame)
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
            ServerFrame.FrameOneofCase.Resync => prev.WithBase(ReducerGate.ApplyResync(((ITopicState)prev).ProtocolBase, frame.Resync, TopicKind.Job)),
            _ => prev with { LastOutcome = ReducerOutcome.Ignored },
        };
    }

    private static JobTopicState ReduceSnapshot(JobTopicState prev, Snapshot? snap)
    {
        if (snap is null || !ReducerGate.CheckTopicMatch(prev.Topic, snap.Topic, TopicKind.Job))
        {
            return prev with { LastOutcome = ReducerOutcome.IgnoredTopic };
        }

        if (snap.StateCase != Snapshot.StateOneofCase.Job || snap.Job is null)
        {
            return prev with { LastOutcome = ReducerOutcome.Ignored };
        }

        var data = snap.Job;
        var raw = data.LogTail.ToByteArray();
        return JobTopicState.Initial(snap.Topic).WithBase(ReducerGate.ResetForSnapshot(snap.Topic, snap.Seq)) with
        {
            Job = data.Job is not null ? ProtoConverters.FromBuildJob(data.Job) : null,
            LogTailBase64 = Convert.ToBase64String(raw),
            LogOffset = data.LogOffset,
            LogNextOffset = data.LogOffset + raw.Length,
        };
    }

    private static JobTopicState ReduceEvent(JobTopicState prev, Event ev)
    {
        var (proceed, nextBase) = ReducerGate.EvaluateEvent(((ITopicState)prev).ProtocolBase, ev, TopicKind.Job);
        var next = prev.WithBase(nextBase);
        if (!proceed)
        {
            return next;
        }

        switch (ev.PayloadCase)
        {
            case Event.PayloadOneofCase.JobLog:
                if (ev.JobLog is not null)
                {
                    var chunk = ev.JobLog.Data.ToByteArray();
                    var offset = ev.JobLog.Offset;
                    var existing = string.IsNullOrEmpty(next.LogTailBase64)
                        ? Array.Empty<byte>()
                        : Convert.FromBase64String(next.LogTailBase64);

                    var logOffset = next.LogOffset;
                    var nextOffset = next.LogNextOffset;
                    byte[] combined;

                    if (existing.Length == 0 && nextOffset == 0)
                    {
                        logOffset = offset;
                        combined = chunk;
                        nextOffset = offset + chunk.Length;
                    }
                    else if (offset == nextOffset)
                    {
                        combined = Concat(existing, chunk, 0);
                        nextOffset = offset + chunk.Length;
                    }
                    else if (offset < nextOffset)
                    {
                        var overlap = nextOffset - offset;
                        if (overlap < chunk.Length)
                        {
                            combined = Concat(existing, chunk, (int)overlap);
                            nextOffset = offset + chunk.Length;
                        }
                        else
                        {
                            combined = existing;
                        }
                    }
                    else
                    {
                        combined = Concat(existing, chunk, 0);
                        nextOffset = offset + chunk.Length;
                    }

                    next = next with
                    {
                        LogTailBase64 = Convert.ToBase64String(combined),
                        LogOffset = logOffset,
                        LogNextOffset = nextOffset,
                    };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.BuildJobQueued:
                if (ev.BuildJobQueued is not null)
                {
                    next = next with { Job = ProtoConverters.ApplyBuildJobPayload(next.Job, ev.BuildJobQueued, "build.job.queued") };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.BuildJobPosition:
                if (ev.BuildJobPosition is not null)
                {
                    next = next with { Job = ProtoConverters.ApplyBuildJobPayload(next.Job, ev.BuildJobPosition, "build.job.position") };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.BuildJobStarted:
                if (ev.BuildJobStarted is not null)
                {
                    next = next with { Job = ProtoConverters.ApplyBuildJobPayload(next.Job, ev.BuildJobStarted, "build.job.started") };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.BuildJobProgress:
                if (ev.BuildJobProgress is not null)
                {
                    next = next with { Job = ProtoConverters.ApplyBuildJobPayload(next.Job, ev.BuildJobProgress, "build.job.progress") };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.BuildJobEnded:
                if (ev.BuildJobEnded is not null)
                {
                    next = next with { Job = ProtoConverters.ApplyBuildJobPayload(next.Job, ev.BuildJobEnded, "build.job.ended") };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.BuildJobRouted:
                if (ev.BuildJobRouted is not null && next.Job is not null)
                {
                    next = next with { Job = ProtoConverters.ApplyBuildJobRouted(next.Job, ev.BuildJobRouted) };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            default:
                return next with { LastOutcome = ReducerOutcome.UnknownEvent };
        }
    }

    private static byte[] Concat(byte[] prefix, byte[] suffix, int suffixOffset)
    {
        var take = suffix.Length - suffixOffset;
        if (take <= 0)
        {
            return prefix;
        }

        var result = new byte[prefix.Length + take];
        Buffer.BlockCopy(prefix, 0, result, 0, prefix.Length);
        Buffer.BlockCopy(suffix, suffixOffset, result, prefix.Length, take);
        return result;
    }
}
