// Shared stream reducer protocol, gap/resync gate, and deterministic canonical JSON serializer
// matching backend/internal/stream/reducers/protocol.go and contracts/conformance/schema.json
// (Dev Plan §2.4, §2.5, §2.7, WP-010, WP-150).

using System.Text.Encodings.Web;
using System.Text.Json;
using System.Text.Json.Nodes;
using System.Text.Json.Serialization;
using Google.Protobuf;
using GuildHall.Core.Gen.V1;

namespace GuildHall.Core.State.Reducers;

/// <summary>All 9 canonical stream topic kinds from contracts/conformance/schema.json.</summary>
public enum TopicKind
{
    Thread,
    Project,
    Me,
    Buildq,
    Job,
    Hub,
    Team,
    Wall,
    Signing,
}

/// <summary>Topic string parsing and formatting utilities.</summary>
public static class TopicKindParser
{
    public static bool TryParseTopic(string? topic, out TopicKind kind)
    {
        if (string.IsNullOrEmpty(topic))
        {
            kind = default;
            return false;
        }

        if (topic.StartsWith("thread:", StringComparison.Ordinal) && topic.Length > "thread:".Length)
        {
            kind = TopicKind.Thread;
            return true;
        }

        if (topic.StartsWith("project:", StringComparison.Ordinal) && topic.Length > "project:".Length)
        {
            kind = TopicKind.Project;
            return true;
        }

        if (topic.StartsWith("job:", StringComparison.Ordinal) && topic.Length > "job:".Length)
        {
            kind = TopicKind.Job;
            return true;
        }

        switch (topic)
        {
            case "me":
                kind = TopicKind.Me;
                return true;
            case "buildq":
                kind = TopicKind.Buildq;
                return true;
            case "hub":
                kind = TopicKind.Hub;
                return true;
            case "team":
                kind = TopicKind.Team;
                return true;
            case "wall":
                kind = TopicKind.Wall;
                return true;
            case "signing":
                kind = TopicKind.Signing;
                return true;
            default:
                kind = default;
                return false;
        }
    }

    public static bool TryParseKindName(string? name, out TopicKind kind)
    {
        switch (name)
        {
            case "thread": kind = TopicKind.Thread; return true;
            case "project": kind = TopicKind.Project; return true;
            case "me": kind = TopicKind.Me; return true;
            case "buildq": kind = TopicKind.Buildq; return true;
            case "job": kind = TopicKind.Job; return true;
            case "hub": kind = TopicKind.Hub; return true;
            case "team": kind = TopicKind.Team; return true;
            case "wall": kind = TopicKind.Wall; return true;
            case "signing": kind = TopicKind.Signing; return true;
            default: kind = default; return false;
        }
    }

    public static string ToTopicName(TopicKind kind, string? entityId = null) => kind switch
    {
        TopicKind.Thread => $"thread:{entityId}",
        TopicKind.Project => $"project:{entityId}",
        TopicKind.Job => $"job:{entityId}",
        TopicKind.Me => "me",
        TopicKind.Buildq => "buildq",
        TopicKind.Hub => "hub",
        TopicKind.Team => "team",
        TopicKind.Wall => "wall",
        TopicKind.Signing => "signing",
        _ => string.Empty,
    };
}

/// <summary>Canonical reducer outcomes matching <c>contracts/conformance/schema.json#/$defs/outcome</c>.</summary>
public static class ReducerOutcome
{
    public const string None = "";
    public const string Snapshot = "snapshot";
    public const string Applied = "applied";
    public const string Duplicate = "duplicate";
    public const string Gap = "gap";
    public const string Resync = "resync";
    public const string AwaitingResync = "awaiting_resync";
    public const string UnknownEvent = "unknown_event";
    public const string Ephemeral = "ephemeral";
    public const string HubStatus = "hub_status";
    public const string Ignored = "ignored";
    public const string IgnoredTopic = "ignored_topic";
}

/// <summary>Common stream protocol metadata flattened at the root of every canonical topic state.</summary>
public sealed record BaseState
{
    [JsonPropertyName("topic")]
    public string Topic { get; init; } = string.Empty;

    [JsonPropertyName("last_seq")]
    public long LastSeq { get; init; }

    [JsonPropertyName("has_snapshot")]
    public bool HasSnapshot { get; init; }

    [JsonPropertyName("needs_resync")]
    public bool NeedsResync { get; init; }

    [JsonPropertyName("resync_reason")]
    public string ResyncReason { get; init; } = string.Empty;

    [JsonPropertyName("resync_from_seq")]
    public long ResyncFromSeq { get; init; }

    [JsonPropertyName("last_outcome")]
    public string LastOutcome { get; init; } = ReducerOutcome.None;
}

/// <summary>Implemented by all 9 canonical immutable topic state records.</summary>
public interface ITopicState
{
    string Topic { get; }
    long LastSeq { get; }
    bool HasSnapshot { get; }
    bool NeedsResync { get; }
    string ResyncReason { get; }
    long ResyncFromSeq { get; }
    string LastOutcome { get; }

    [JsonIgnore]
    BaseState ProtocolBase => new()
    {
        Topic = Topic,
        LastSeq = LastSeq,
        HasSnapshot = HasSnapshot,
        NeedsResync = NeedsResync,
        ResyncReason = ResyncReason,
        ResyncFromSeq = ResyncFromSeq,
        LastOutcome = LastOutcome,
    };
}

/// <summary>Shared pure protocol helpers matching <c>backend/internal/stream/reducers/protocol.go</c>.</summary>
internal static class ReducerGate
{
    public static bool CheckTopicMatch(string currentTopic, string? incomingTopic, TopicKind expectedKind)
    {
        if (string.IsNullOrEmpty(incomingTopic))
        {
            return false;
        }

        if (!TopicKindParser.TryParseTopic(incomingTopic, out var inKind) || inKind != expectedKind)
        {
            return false;
        }

        if (string.IsNullOrEmpty(currentTopic))
        {
            return true;
        }

        return string.Equals(currentTopic, incomingTopic, StringComparison.Ordinal);
    }

    public static (bool Proceed, BaseState NextBase) EvaluateEvent(BaseState prev, Event? ev, TopicKind kind)
    {
        if (ev is null || !CheckTopicMatch(prev.Topic, ev.Topic, kind))
        {
            return (false, prev with { LastOutcome = ReducerOutcome.IgnoredTopic });
        }

        var seq = ev.Seq;
        if (seq <= 0)
        {
            return (false, prev with { LastOutcome = ReducerOutcome.Ignored });
        }

        if (prev.NeedsResync && !string.Equals(prev.ResyncReason, "gap", StringComparison.Ordinal))
        {
            return (false, prev with { LastOutcome = ReducerOutcome.AwaitingResync });
        }

        if (seq <= prev.LastSeq)
        {
            return (false, prev with { LastOutcome = ReducerOutcome.Duplicate });
        }

        if (seq != prev.LastSeq + 1)
        {
            return (false, prev with
            {
                NeedsResync = true,
                ResyncReason = "gap",
                ResyncFromSeq = prev.LastSeq,
                LastOutcome = ReducerOutcome.Gap,
            });
        }

        return (true, prev with
        {
            Topic = string.IsNullOrEmpty(prev.Topic) ? ev.Topic : prev.Topic,
            LastSeq = seq,
            NeedsResync = false,
            ResyncReason = string.Empty,
            ResyncFromSeq = 0,
        });
    }

    public static BaseState ApplyResync(BaseState prev, Resync? resync, TopicKind kind)
    {
        if (resync is null || !CheckTopicMatch(prev.Topic, resync.Topic, kind))
        {
            return prev with { LastOutcome = ReducerOutcome.IgnoredTopic };
        }

        var reason = string.IsNullOrEmpty(resync.Reason) ? "resync" : resync.Reason;
        return prev with
        {
            Topic = string.IsNullOrEmpty(prev.Topic) ? resync.Topic : prev.Topic,
            NeedsResync = true,
            ResyncReason = reason,
            ResyncFromSeq = 0,
            LastOutcome = ReducerOutcome.Resync,
        };
    }

    public static BaseState ResetForSnapshot(string topic, long seq) => new()
    {
        Topic = topic,
        LastSeq = seq,
        HasSnapshot = true,
        NeedsResync = false,
        ResyncReason = string.Empty,
        ResyncFromSeq = 0,
        LastOutcome = ReducerOutcome.Snapshot,
    };

    public static TState ReduceBatch<TState>(TState state, Batch? batch, Func<TState, Event, TState> applyOne)
        where TState : ITopicState
    {
        if (batch is null || batch.Events.Count == 0)
        {
            return state;
        }

        var cur = state;
        foreach (var ev in batch.Events)
        {
            cur = applyOne(cur, ev);
            if (cur.LastOutcome is ReducerOutcome.Gap or ReducerOutcome.AwaitingResync)
            {
                break;
            }
        }

        return cur;
    }
}

/// <summary>
/// Deterministic canonical JSON encoder (lexicographically sorted keys at every nesting level)
/// and proto3 JSON frame parser for conformance verification.
/// </summary>
public static class CanonicalStateJson
{
    private static readonly JsonParser FrameParser = new(
        JsonParser.Settings.Default.WithIgnoreUnknownFields(true));

    private static readonly JsonSerializerOptions WriteOptions = new()
    {
        WriteIndented = false,
        Encoder = JavaScriptEncoder.UnsafeRelaxedJsonEscaping,
    };

    /// <summary>Parses a proto3 JSON <c>guildhall.v1.ServerFrame</c>, discarding unknown fields (§2.5).</summary>
    public static ServerFrame ParseServerFrameJson(string protoJson)
    {
        ArgumentException.ThrowIfNullOrWhiteSpace(protoJson);
        return FrameParser.Parse<ServerFrame>(protoJson);
    }

    /// <summary>Serializes any canonical reducer state into compact sorted-key JSON.</summary>
    public static string SerializeState(object state)
    {
        ArgumentNullException.ThrowIfNull(state);
        var node = JsonSerializer.SerializeToNode(state);
        var sorted = SortKeys(node);
        return sorted?.ToJsonString(WriteOptions) ?? "null";
    }

    /// <summary>Normalizes any arbitrary JSON string into compact sorted-key JSON for exact comparison.</summary>
    public static string NormalizeJson(string rawJson)
    {
        var node = JsonNode.Parse(rawJson);
        var sorted = SortKeys(node);
        return sorted?.ToJsonString(WriteOptions) ?? "null";
    }

    private static JsonNode? SortKeys(JsonNode? node)
    {
        if (node is null)
        {
            return null;
        }

        if (node is JsonObject obj)
        {
            var sorted = new JsonObject();
            foreach (var kv in obj.OrderBy(static pair => pair.Key, StringComparer.Ordinal))
            {
                sorted[kv.Key] = SortKeys(kv.Value?.DeepClone());
            }

            return sorted;
        }

        if (node is JsonArray arr)
        {
            var outArr = new JsonArray();
            foreach (var item in arr)
            {
                outArr.Add(SortKeys(item?.DeepClone()));
            }

            return outArr;
        }

        return node.DeepClone();
    }
}

/// <summary>Top-level pure dispatcher routing any <see cref="ServerFrame"/> to its canonical topic reducer.</summary>
public static class StreamReducerDispatcher
{
    public static ITopicState CreateInitialState(TopicKind kind, string topic) => kind switch
    {
        TopicKind.Thread => ThreadState.Initial(topic),
        TopicKind.Project => ProjectState.Initial(topic),
        TopicKind.Me => MeState.Initial(),
        TopicKind.Buildq => BuildqState.Initial(),
        TopicKind.Job => JobTopicState.Initial(topic),
        TopicKind.Hub => HubState.Initial(),
        TopicKind.Team => TeamState.Initial(),
        TopicKind.Wall => WallState.Initial(),
        TopicKind.Signing => SigningState.Initial(),
        _ => throw new ArgumentOutOfRangeException(nameof(kind), kind, "Unknown topic kind."),
    };

    public static ITopicState Reduce(ITopicState state, ServerFrame? frame) => state switch
    {
        ThreadState ts => ThreadReducer.Reduce(ts, frame),
        ProjectState ps => ProjectReducer.Reduce(ps, frame),
        MeState ms => MeReducer.Reduce(ms, frame),
        BuildqState bs => BuildQueueReducer.Reduce(bs, frame),
        JobTopicState js => JobReducer.Reduce(js, frame),
        HubState hs => HubReducer.Reduce(hs, frame),
        TeamState tms => TeamReducer.Reduce(tms, frame),
        WallState ws => WallReducer.Reduce(ws, frame),
        SigningState ss => SigningReducer.Reduce(ss, frame),
        _ => throw new ArgumentException($"Unsupported reducer state type '{state.GetType().Name}'.", nameof(state)),
    };
}
