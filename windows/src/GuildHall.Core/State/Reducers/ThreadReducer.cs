// Canonical pure immutable reducer for topic `thread:<id>` (matching backend/internal/stream/reducers/thread.go).

using System.Collections.Immutable;
using System.Text.Json.Serialization;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;

namespace GuildHall.Core.State.Reducers;

/// <summary>Canonical immutable reducer state for topic <c>thread:&lt;id&gt;</c>.</summary>
public sealed record ThreadState : ITopicState
{
    [JsonPropertyName("topic")] public string Topic { get; init; } = string.Empty;
    [JsonPropertyName("last_seq")] public long LastSeq { get; init; }
    [JsonPropertyName("has_snapshot")] public bool HasSnapshot { get; init; }
    [JsonPropertyName("needs_resync")] public bool NeedsResync { get; init; }
    [JsonPropertyName("resync_reason")] public string ResyncReason { get; init; } = string.Empty;
    [JsonPropertyName("resync_from_seq")] public long ResyncFromSeq { get; init; }
    [JsonPropertyName("last_outcome")] public string LastOutcome { get; init; } = ReducerOutcome.None;

    [JsonPropertyName("thread")] public ThreadRecord? Thread { get; init; }
    [JsonPropertyName("messages")] public ImmutableArray<MessageRecord> Messages { get; init; } = ImmutableArray<MessageRecord>.Empty;
    [JsonPropertyName("running_turn")] public TurnRecord? RunningTurn { get; init; }
    [JsonPropertyName("last_turn")] public TurnRecord? LastTurn { get; init; }
    [JsonPropertyName("queued")] public ImmutableArray<MessageRecord> Queued { get; init; } = ImmutableArray<MessageRecord>.Empty;
    [JsonPropertyName("waiting")] public TurnWaitingState? Waiting { get; init; }
    [JsonPropertyName("streaming_items")] public ImmutableArray<StreamingTextState> StreamingItems { get; init; } = ImmutableArray<StreamingTextState>.Empty;
    [JsonPropertyName("plan")] public ImmutableArray<PlanStepState> Plan { get; init; } = ImmutableArray<PlanStepState>.Empty;
    [JsonPropertyName("tools")] public ImmutableArray<AgentToolState> Tools { get; init; } = ImmutableArray<AgentToolState>.Empty;
    [JsonPropertyName("files_changed")] public ImmutableArray<AgentFileChangeState> FilesChanged { get; init; } = ImmutableArray<AgentFileChangeState>.Empty;
    [JsonPropertyName("pending_question")] public AgentQuestionState? PendingQuestion { get; init; }
    [JsonPropertyName("approvals")] public ImmutableArray<ApprovalState> Approvals { get; init; } = ImmutableArray<ApprovalState>.Empty;
    [JsonPropertyName("locks")] public ImmutableArray<LockState> Locks { get; init; } = ImmutableArray<LockState>.Empty;
    [JsonPropertyName("catch_up")] public CatchUpCardState? CatchUp { get; init; }
    [JsonPropertyName("side_effects")] public ImmutableArray<SideEffectRecord> SideEffects { get; init; } = ImmutableArray<SideEffectRecord>.Empty;
    [JsonPropertyName("jobs")] public ImmutableArray<BuildJobRecord> Jobs { get; init; } = ImmutableArray<BuildJobRecord>.Empty;
    [JsonPropertyName("signoffs")] public ImmutableArray<SignOffRequestRecord> Signoffs { get; init; } = ImmutableArray<SignOffRequestRecord>.Empty;
    [JsonPropertyName("decisions")] public ImmutableArray<DecisionRecord> Decisions { get; init; } = ImmutableArray<DecisionRecord>.Empty;
    [JsonPropertyName("interrupted")] public InterruptedState? Interrupted { get; init; }
    [JsonPropertyName("presence")] public ImmutableArray<MemberPresenceState> Presence { get; init; } = ImmutableArray<MemberPresenceState>.Empty;
    [JsonPropertyName("typing_member_ids")] public ImmutableArray<string> TypingMemberIds { get; init; } = ImmutableArray<string>.Empty;

    public static ThreadState Initial(string topic) => new() { Topic = topic };

    internal ThreadState WithBase(BaseState b) => this with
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

/// <summary>Pure immutable reducer for <c>thread:&lt;id&gt;</c> topics.</summary>
public static class ThreadReducer
{
    public static ThreadState Reduce(ThreadState prev, ServerFrame? frame)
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
            ServerFrame.FrameOneofCase.Resync => prev.WithBase(ReducerGate.ApplyResync(((ITopicState)prev).ProtocolBase, frame.Resync, TopicKind.Thread)),
            ServerFrame.FrameOneofCase.PresenceUpdate => ReducePresence(prev, frame.PresenceUpdate),
            ServerFrame.FrameOneofCase.TypingUpdate => ReduceTyping(prev, frame.TypingUpdate),
            _ => prev with { LastOutcome = ReducerOutcome.Ignored },
        };
    }

    private static string ThreadIdOf(ThreadState s)
    {
        if (s.Thread is not null && !string.IsNullOrEmpty(s.Thread.Id))
        {
            return s.Thread.Id;
        }

        return s.Topic.StartsWith("thread:", StringComparison.Ordinal)
            ? s.Topic["thread:".Length..]
            : s.Topic;
    }

    private static ThreadState ReduceSnapshot(ThreadState prev, Snapshot? snap)
    {
        if (snap is null || !ReducerGate.CheckTopicMatch(prev.Topic, snap.Topic, TopicKind.Thread))
        {
            return prev with { LastOutcome = ReducerOutcome.IgnoredTopic };
        }

        if (snap.StateCase != Snapshot.StateOneofCase.Thread || snap.Thread is null)
        {
            return prev with { LastOutcome = ReducerOutcome.Ignored };
        }

        var data = snap.Thread;
        var catchUp = data.CatchUp is null
            ? null
            : new CatchUpCardState
            {
                ThreadId = data.CatchUp.ThreadId,
                Text = data.CatchUp.Text,
                UpdatedAt = data.CatchUp.UpdatedAt,
                UpdatedBy = data.CatchUp.UpdatedBy,
                Version = data.CatchUp.Version,
                CoversUpToSeq = data.CatchUp.CoversUpToSeq,
            };

        return ThreadState.Initial(snap.Topic).WithBase(ReducerGate.ResetForSnapshot(snap.Topic, snap.Seq)) with
        {
            Thread = ProtoConverters.FromThread(data.Thread),
            Messages = data.Messages.Select(ProtoConverters.FromMessage).ToImmutableArray(),
            RunningTurn = ProtoConverters.FromTurn(data.RunningTurn),
            Queued = data.Queued.Select(ProtoConverters.FromMessage).ToImmutableArray(),
            CatchUp = catchUp,
            SideEffects = data.OpenSideEffects.Select(FromSideEffect).ToImmutableArray(),
            Jobs = data.Jobs.Select(ProtoConverters.FromBuildJob).ToImmutableArray(),
            Signoffs = data.Signoffs.Select(ProtoConverters.FromSignOff).ToImmutableArray(),
        };
    }

    private static ThreadState ReducePresence(ThreadState prev, PresenceUpdate? p)
    {
        var tid = ThreadIdOf(prev);
        if (p is null || string.IsNullOrEmpty(p.ThreadId) || (!string.IsNullOrEmpty(tid) && !string.Equals(p.ThreadId, tid, StringComparison.Ordinal)))
        {
            return prev with { LastOutcome = ReducerOutcome.IgnoredTopic };
        }

        var pres = p.Members
            .Select(m => new MemberPresenceState
            {
                MemberId = m.MemberId,
                State = ProtoEnumName.Get(m.State),
            })
            .OrderBy(static m => m.MemberId, StringComparer.Ordinal)
            .ToImmutableArray();

        return prev with { Presence = pres, LastOutcome = ReducerOutcome.Ephemeral };
    }

    private static ThreadState ReduceTyping(ThreadState prev, TypingUpdate? t)
    {
        var tid = ThreadIdOf(prev);
        if (t is null || string.IsNullOrEmpty(t.ThreadId) || (!string.IsNullOrEmpty(tid) && !string.Equals(t.ThreadId, tid, StringComparison.Ordinal)))
        {
            return prev with { LastOutcome = ReducerOutcome.IgnoredTopic };
        }

        var typing = prev.TypingMemberIds;
        if (!string.IsNullOrEmpty(t.MemberId) && !typing.Contains(t.MemberId, StringComparer.Ordinal))
        {
            typing = typing.Add(t.MemberId).Sort(StringComparer.Ordinal);
        }

        return prev with { TypingMemberIds = typing, LastOutcome = ReducerOutcome.Ephemeral };
    }

    private static SideEffectRecord FromSideEffect(SideEffect? se) => se is null
        ? new SideEffectRecord()
        : new SideEffectRecord
        {
            Id = se.Id,
            OriginKind = se.OriginKind,
            OriginId = se.OriginId,
            ThreadId = se.ThreadId,
            InitiatorId = se.InitiatorId,
            Kind = se.Kind,
            Target = se.Target,
            State = ProtoEnumName.Get(se.State),
            Attempts = se.Attempts,
            Result = se.Result,
            CreatedAt = se.CreatedAt,
            UpdatedAt = se.UpdatedAt,
            ResolvedBy = se.ResolvedBy,
            Resolution = se.Resolution,
        };

    private static ThreadState TouchMeta(ThreadState s, Event ev)
    {
        if (s.Thread is null)
        {
            return s;
        }

        return s with
        {
            Thread = s.Thread with
            {
                LastSeq = ev.Seq,
                UpdatedAt = ev.At > 0 ? ev.At : s.Thread.UpdatedAt,
            },
        };
    }

    private static ThreadState ReduceEvent(ThreadState prev, Event ev)
    {
        var (proceed, nextBase) = ReducerGate.EvaluateEvent(((ITopicState)prev).ProtocolBase, ev, TopicKind.Thread);
        var next = prev.WithBase(nextBase);
        if (!proceed)
        {
            return next;
        }

        switch (ev.PayloadCase)
        {
            case Event.PayloadOneofCase.MessageAdded:
                if (ev.MessageAdded?.Message is not null)
                {
                    var msg = ProtoConverters.FromMessage(ev.MessageAdded.Message);
                    var msgs = ProtoConverters.Upsert(next.Messages, msg, m => m.Id == msg.Id);
                    var typing = RemoveString(next.TypingMemberIds, msg.SenderId);
                    var queued = next.Queued;
                    var thread = next.Thread;
                    var runningTurn = next.RunningTurn;
                    var pendingQ = next.PendingQuestion;

                    if (msg.State == ProtoEnumName.Get(MessageState.Queued))
                    {
                        queued = ProtoConverters.Upsert(queued, msg, m => m.Id == msg.Id);
                        if (thread is not null)
                        {
                            thread = thread with { QueuedMessages = queued.Length };
                        }
                    }

                    if (msg.Mode == ProtoEnumName.Get(MessageMode.Steer) && runningTurn is not null)
                    {
                        runningTurn = runningTurn with { State = ProtoEnumName.Get(TurnState.Steering) };
                    }

                    if (msg.Kind == ProtoEnumName.Get(MessageKind.Prompt) && pendingQ is not null)
                    {
                        pendingQ = null;
                        if (thread is not null &&
                            thread.Status == ProtoEnumName.Get(ThreadStatus.NeedsInput) &&
                            runningTurn is not null)
                        {
                            thread = thread with { Status = ProtoEnumName.Get(ThreadStatus.Running) };
                        }
                    }

                    next = TouchMeta(next with
                    {
                        Messages = msgs,
                        TypingMemberIds = typing,
                        Queued = queued,
                        Thread = thread,
                        RunningTurn = runningTurn,
                        PendingQuestion = pendingQ,
                    }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.MessageEdited:
                if (ev.MessageEdited?.Message is not null)
                {
                    var msg = ProtoConverters.FromMessage(ev.MessageEdited.Message);
                    var msgs = ProtoConverters.Upsert(next.Messages, msg, m => m.Id == msg.Id);
                    var queued = next.Queued;
                    for (var i = 0; i < queued.Length; i++)
                    {
                        if (queued[i].Id == msg.Id)
                        {
                            queued = queued.SetItem(i, msg);
                        }
                    }

                    next = TouchMeta(next with { Messages = msgs, Queued = queued }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.MessageWithdrawn:
                if (ev.MessageWithdrawn?.Message is not null)
                {
                    var msg = ProtoConverters.FromMessage(ev.MessageWithdrawn.Message);
                    if (msg.State == ProtoEnumName.Get(MessageState.Unspecified))
                    {
                        msg = msg with { State = ProtoEnumName.Get(MessageState.Withdrawn) };
                    }

                    var msgs = ProtoConverters.Upsert(next.Messages, msg, m => m.Id == msg.Id);
                    var queued = ProtoConverters.RemoveWhere(next.Queued, m => m.Id == msg.Id);
                    var thread = next.Thread is not null ? next.Thread with { QueuedMessages = queued.Length } : null;
                    next = TouchMeta(next with { Messages = msgs, Queued = queued, Thread = thread }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.QueueChanged:
                if (ev.QueueChanged is not null)
                {
                    var byId = new Dictionary<string, MessageRecord>(StringComparer.Ordinal);
                    foreach (var m in next.Messages) byId[m.Id] = m;
                    foreach (var m in next.Queued) byId[m.Id] = m;

                    var rebuilt = ImmutableArray.CreateBuilder<MessageRecord>(ev.QueueChanged.MessageIds.Count);
                    foreach (var id in ev.QueueChanged.MessageIds)
                    {
                        rebuilt.Add(byId.TryGetValue(id, out var existing)
                            ? existing
                            : new MessageRecord
                            {
                                Id = id,
                                ThreadId = ev.QueueChanged.ThreadId,
                                State = ProtoEnumName.Get(MessageState.Queued),
                            });
                    }

                    var queued = rebuilt.ToImmutable();
                    var thread = next.Thread is not null ? next.Thread with { QueuedMessages = queued.Length } : null;
                    next = TouchMeta(next with { Queued = queued, Thread = thread }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.TurnStarted:
                if (ev.TurnStarted?.Turn is not null)
                {
                    var turn = ProtoConverters.FromTurn(ev.TurnStarted.Turn)!;
                    var thread = next.Thread is not null
                        ? next.Thread with { Status = ProtoEnumName.Get(ThreadStatus.Running), WaitingReason = string.Empty }
                        : null;
                    var msgs = next.Messages;
                    var queued = next.Queued;

                    if (turn.MergedMessageSeqs.Length > 0)
                    {
                        var merged = new HashSet<long>(turn.MergedMessageSeqs);
                        var inTurnState = ProtoEnumName.Get(MessageState.InTurn);
                        var msgBuilder = msgs.ToBuilder();
                        for (var i = 0; i < msgBuilder.Count; i++)
                        {
                            if (merged.Contains(msgBuilder[i].Seq))
                            {
                                msgBuilder[i] = msgBuilder[i] with { State = inTurnState, TurnId = turn.Id };
                            }
                        }

                        msgs = msgBuilder.ToImmutable();
                        queued = ProtoConverters.RemoveWhere(queued, q => merged.Contains(q.Seq));
                        if (thread is not null)
                        {
                            thread = thread with { QueuedMessages = queued.Length };
                        }
                    }

                    next = TouchMeta(next with
                    {
                        RunningTurn = turn,
                        Waiting = null,
                        PendingQuestion = null,
                        Interrupted = null,
                        StreamingItems = ImmutableArray<StreamingTextState>.Empty,
                        Plan = ImmutableArray<PlanStepState>.Empty,
                        Tools = ImmutableArray<AgentToolState>.Empty,
                        FilesChanged = ImmutableArray<AgentFileChangeState>.Empty,
                        Thread = thread,
                        Messages = msgs,
                        Queued = queued,
                    }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.TurnWaiting:
                if (ev.TurnWaiting is not null)
                {
                    var tw = ev.TurnWaiting;
                    TurnWaitingDetailState? detail = null;
                    if (tw.Detail is not null)
                    {
                        var d = tw.Detail;
                        detail = new TurnWaitingDetailState
                        {
                            WindowEndAt = ProtoConverters.Opt(d.HasWindowEndAt, d.WindowEndAt),
                            WindowStartAt = ProtoConverters.Opt(d.HasWindowStartAt, d.WindowStartAt),
                            EtaAt = ProtoConverters.Opt(d.HasEtaAt, d.EtaAt),
                            ExpectedDurationS = ProtoConverters.Opt(d.HasExpectedDurationS, d.ExpectedDurationS),
                            NAhead = ProtoConverters.Opt(d.HasNAhead, d.NAhead),
                            StartedByName = d.StartedByName,
                            ActionKey = d.ActionKey,
                            LockResource = d.LockResource,
                            JobId = d.JobId,
                        };
                    }

                    var runningTurn = next.RunningTurn;
                    if (runningTurn is not null && (string.IsNullOrEmpty(tw.TurnId) || runningTurn.Id == tw.TurnId))
                    {
                        runningTurn = runningTurn with { State = ProtoEnumName.Get(TurnState.Waiting) };
                    }

                    var thread = next.Thread is not null
                        ? next.Thread with { Status = ProtoEnumName.Get(ThreadStatus.Waiting), WaitingReason = tw.Reason }
                        : null;

                    next = TouchMeta(next with
                    {
                        Waiting = new TurnWaitingState { TurnId = tw.TurnId, Reason = tw.Reason, Detail = detail },
                        RunningTurn = runningTurn,
                        Thread = thread,
                    }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.TurnEnded:
                if (ev.TurnEnded?.Turn is not null)
                {
                    var protoTurn = ev.TurnEnded.Turn;
                    var turn = ProtoConverters.FromTurn(protoTurn)!;
                    var thread = next.Thread;
                    if (thread is not null)
                    {
                        var newStatus = protoTurn.State switch
                        {
                            TurnState.Stopped => ProtoEnumName.Get(ThreadStatus.Stopped),
                            TurnState.Interrupted => ProtoEnumName.Get(ThreadStatus.Interrupted),
                            _ => ProtoEnumName.Get(ThreadStatus.Idle),
                        };
                        thread = thread with { WaitingReason = string.Empty, Status = newStatus };
                    }

                    var msgs = next.Messages;
                    if (protoTurn.State == TurnState.Completed)
                    {
                        var inTurn = ProtoEnumName.Get(MessageState.InTurn);
                        var answered = ProtoEnumName.Get(MessageState.Answered);
                        var builder = msgs.ToBuilder();
                        for (var i = 0; i < builder.Count; i++)
                        {
                            if (builder[i].TurnId == turn.Id && builder[i].State == inTurn)
                            {
                                builder[i] = builder[i] with { State = answered };
                            }
                        }

                        msgs = builder.ToImmutable();
                    }

                    next = TouchMeta(next with
                    {
                        LastTurn = turn,
                        RunningTurn = null,
                        Waiting = null,
                        PendingQuestion = null,
                        StreamingItems = ImmutableArray<StreamingTextState>.Empty,
                        Thread = thread,
                        Messages = msgs,
                    }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.AgentTextDelta:
                if (ev.AgentTextDelta is not null)
                {
                    var d = ev.AgentTextDelta;
                    var items = next.StreamingItems;
                    var found = false;
                    for (var i = 0; i < items.Length; i++)
                    {
                        if (items[i].ItemId == d.ItemId && items[i].Kind == "text")
                        {
                            items = items.SetItem(i, items[i] with { Text = items[i].Text + d.Text });
                            found = true;
                            break;
                        }
                    }

                    if (!found)
                    {
                        items = items.Add(new StreamingTextState
                        {
                            TurnId = d.TurnId,
                            ItemId = d.ItemId,
                            Kind = "text",
                            Text = d.Text,
                        });
                    }

                    var runningTurn = next.RunningTurn;
                    if (runningTurn is not null &&
                        (runningTurn.State == ProtoEnumName.Get(TurnState.Steering) ||
                         runningTurn.State == ProtoEnumName.Get(TurnState.Waiting)))
                    {
                        runningTurn = runningTurn with { State = ProtoEnumName.Get(TurnState.Running) };
                    }

                    var waiting = next.Waiting;
                    var thread = next.Thread;
                    if (waiting is not null)
                    {
                        waiting = null;
                        if (thread is not null)
                        {
                            thread = thread with
                            {
                                Status = ProtoEnumName.Get(ThreadStatus.Running),
                                WaitingReason = string.Empty,
                            };
                        }
                    }

                    next = TouchMeta(next with
                    {
                        StreamingItems = items,
                        RunningTurn = runningTurn,
                        Waiting = waiting,
                        Thread = thread,
                    }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.AgentTextFinal:
                if (ev.AgentTextFinal is not null)
                {
                    var f = ev.AgentTextFinal;
                    var items = ProtoConverters.RemoveWhere(next.StreamingItems, it => it.ItemId == f.ItemId && it.Kind == "text");
                    var msgs = next.Messages;
                    if (!string.IsNullOrEmpty(f.MessageId))
                    {
                        var agentMsg = new MessageRecord
                        {
                            Id = f.MessageId,
                            ThreadId = ThreadIdOf(next),
                            Seq = ev.Seq,
                            Kind = ProtoEnumName.Get(MessageKind.Agent),
                            Mode = ProtoEnumName.Get(MessageMode.Unspecified),
                            State = ProtoEnumName.Get(MessageState.Answered),
                            Text = f.Text,
                            TurnId = f.TurnId,
                            CreatedAt = ev.At,
                        };
                        msgs = ProtoConverters.Upsert(msgs, agentMsg, m => m.Id == agentMsg.Id);
                    }

                    next = TouchMeta(next with { StreamingItems = items, Messages = msgs }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.AgentReasoningSummary:
                if (ev.AgentReasoningSummary is not null)
                {
                    var r = ev.AgentReasoningSummary;
                    var items = next.StreamingItems;
                    var found = false;
                    for (var i = 0; i < items.Length; i++)
                    {
                        if (items[i].ItemId == r.ItemId && items[i].Kind == "reasoning")
                        {
                            items = items.SetItem(i, items[i] with { Text = r.Text });
                            found = true;
                            break;
                        }
                    }

                    if (!found)
                    {
                        items = items.Add(new StreamingTextState
                        {
                            TurnId = r.TurnId,
                            ItemId = r.ItemId,
                            Kind = "reasoning",
                            Text = r.Text,
                        });
                    }

                    next = TouchMeta(next with { StreamingItems = items }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.AgentPlan:
                if (ev.AgentPlan is not null)
                {
                    var steps = ev.AgentPlan.Steps
                        .Select(st => new PlanStepState { Title = st.Title, State = st.State })
                        .ToImmutableArray();
                    next = TouchMeta(next with { Plan = steps }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.AgentToolStarted:
                if (ev.AgentToolStarted is not null)
                {
                    next = TouchMeta(next with { Tools = UpsertTool(next.Tools, ev.AgentToolStarted) }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.AgentToolUpdated:
                if (ev.AgentToolUpdated is not null)
                {
                    next = TouchMeta(next with { Tools = UpsertTool(next.Tools, ev.AgentToolUpdated) }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.AgentToolEnded:
                if (ev.AgentToolEnded is not null)
                {
                    next = TouchMeta(next with { Tools = UpsertTool(next.Tools, ev.AgentToolEnded) }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.AgentTerminalOutput:
                if (ev.AgentTerminalOutput is not null)
                {
                    var term = ev.AgentTerminalOutput;
                    var tools = next.Tools;
                    var idx = -1;
                    for (var i = 0; i < tools.Length; i++)
                    {
                        if (tools[i].CallId == term.CallId)
                        {
                            idx = i;
                            break;
                        }
                    }

                    if (idx == -1)
                    {
                        tools = tools.Add(new AgentToolState
                        {
                            TurnId = term.TurnId,
                            CallId = term.CallId,
                            State = "running",
                        });
                        idx = tools.Length - 1;
                    }

                    var existingBytes = string.IsNullOrEmpty(tools[idx].TerminalOutputBase64)
                        ? Array.Empty<byte>()
                        : Convert.FromBase64String(tools[idx].TerminalOutputBase64);
                    var chunk = term.Data.ToByteArray();
                    var combined = new byte[existingBytes.Length + chunk.Length];
                    Buffer.BlockCopy(existingBytes, 0, combined, 0, existingBytes.Length);
                    Buffer.BlockCopy(chunk, 0, combined, existingBytes.Length, chunk.Length);
                    tools = tools.SetItem(idx, tools[idx] with { TerminalOutputBase64 = Convert.ToBase64String(combined) });
                    next = TouchMeta(next with { Tools = tools }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.AgentFileChanged:
                if (ev.AgentFileChanged is not null)
                {
                    var fc = new AgentFileChangeState
                    {
                        TurnId = ev.AgentFileChanged.TurnId,
                        Path = ev.AgentFileChanged.Path,
                        Change = ev.AgentFileChanged.Change,
                        Additions = ev.AgentFileChanged.Additions,
                        Deletions = ev.AgentFileChanged.Deletions,
                    };
                    next = TouchMeta(next with { FilesChanged = ProtoConverters.Upsert(next.FilesChanged, fc, x => x.Path == fc.Path) }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.AgentUsage:
                if (ev.AgentUsage is not null && next.RunningTurn is not null)
                {
                    var u = ev.AgentUsage;
                    var turn = next.RunningTurn;
                    if (string.IsNullOrEmpty(u.TurnId) || turn.Id == u.TurnId)
                    {
                        turn = turn with
                        {
                            TokensIn = u.TokensIn,
                            TokensOut = u.TokensOut,
                            CostMicro = u.CostMicro,
                        };
                    }

                    next = TouchMeta(next with { RunningTurn = turn }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.AgentQuestion:
                if (ev.AgentQuestion is not null)
                {
                    var q = ev.AgentQuestion;
                    var thread = next.Thread is not null
                        ? next.Thread with { Status = ProtoEnumName.Get(ThreadStatus.NeedsInput) }
                        : null;
                    next = TouchMeta(next with
                    {
                        PendingQuestion = new AgentQuestionState
                        {
                            TurnId = q.TurnId,
                            Question = q.Question,
                            Options = ProtoConverters.ToStrings(q.Options),
                        },
                        Thread = thread,
                    }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.ApprovalRequested:
                if (ev.ApprovalRequested is not null)
                {
                    next = TouchMeta(next with { Approvals = UpsertApproval(next.Approvals, ev.ApprovalRequested) }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.ApprovalUpdated:
                if (ev.ApprovalUpdated is not null)
                {
                    next = TouchMeta(next with { Approvals = UpsertApproval(next.Approvals, ev.ApprovalUpdated) }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.BuildJobQueued:
                return ApplyJobEvent(next, ev, ev.BuildJobQueued, "build.job.queued");

            case Event.PayloadOneofCase.BuildJobPosition:
                return ApplyJobEvent(next, ev, ev.BuildJobPosition, "build.job.position");

            case Event.PayloadOneofCase.BuildJobStarted:
                return ApplyJobEvent(next, ev, ev.BuildJobStarted, "build.job.started");

            case Event.PayloadOneofCase.BuildJobProgress:
                return ApplyJobEvent(next, ev, ev.BuildJobProgress, "build.job.progress");

            case Event.PayloadOneofCase.BuildJobEnded:
                return ApplyJobEvent(next, ev, ev.BuildJobEnded, "build.job.ended");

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

                    next = TouchMeta(next with { Jobs = jobs }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.LockWaiting:
                if (ev.LockWaiting is not null)
                {
                    var l = new LockState
                    {
                        Resource = ev.LockWaiting.Resource,
                        State = "waiting",
                        HolderTurnId = ev.LockWaiting.HolderTurnId,
                        FencingToken = ev.LockWaiting.FencingToken,
                        WaitingTurnId = ev.LockWaiting.WaitingTurnId,
                    };
                    next = TouchMeta(next with { Locks = ProtoConverters.Upsert(next.Locks, l, x => x.Resource == l.Resource) }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.LockAcquired:
                if (ev.LockAcquired is not null)
                {
                    var l = new LockState
                    {
                        Resource = ev.LockAcquired.Resource,
                        State = "held",
                        HolderTurnId = ev.LockAcquired.HolderTurnId,
                        FencingToken = ev.LockAcquired.FencingToken,
                        WaitingTurnId = string.Empty,
                    };
                    next = TouchMeta(next with { Locks = ProtoConverters.Upsert(next.Locks, l, x => x.Resource == l.Resource) }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.LockReleased:
                if (ev.LockReleased is not null)
                {
                    var locks = ProtoConverters.RemoveWhere(next.Locks, l => l.Resource == ev.LockReleased.Resource);
                    next = TouchMeta(next with { Locks = locks }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.SideEffectPlanned:
                return ApplySideEffectEvent(next, ev, ev.SideEffectPlanned);

            case Event.PayloadOneofCase.SideEffectConfirmed:
                return ApplySideEffectEvent(next, ev, ev.SideEffectConfirmed);

            case Event.PayloadOneofCase.SideEffectFailed:
                return ApplySideEffectEvent(next, ev, ev.SideEffectFailed);

            case Event.PayloadOneofCase.SideEffectUncertain:
                return ApplySideEffectEvent(next, ev, ev.SideEffectUncertain);

            case Event.PayloadOneofCase.CatchupUpdated:
                if (ev.CatchupUpdated?.Card is not null)
                {
                    var c = ev.CatchupUpdated.Card;
                    next = TouchMeta(next with
                    {
                        CatchUp = new CatchUpCardState
                        {
                            ThreadId = c.ThreadId,
                            Text = c.Text,
                            UpdatedAt = c.UpdatedAt,
                            UpdatedBy = c.UpdatedBy,
                            Version = c.Version,
                            CoversUpToSeq = c.CoversUpToSeq,
                        },
                    }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.CommentAdded:
                if (ev.CommentAdded?.Message is not null)
                {
                    var msg = ProtoConverters.FromMessage(ev.CommentAdded.Message);
                    next = TouchMeta(next with
                    {
                        Messages = ProtoConverters.Upsert(next.Messages, msg, m => m.Id == msg.Id),
                        TypingMemberIds = RemoveString(next.TypingMemberIds, msg.SenderId),
                    }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.ReactionChanged:
                if (ev.ReactionChanged is not null)
                {
                    var msgs = next.Messages;
                    for (var i = 0; i < msgs.Length; i++)
                    {
                        if (msgs[i].Id == ev.ReactionChanged.MessageId)
                        {
                            msgs = msgs.SetItem(i, msgs[i] with { Reactions = ProtoConverters.FromReactions(ev.ReactionChanged.Reactions) });
                            break;
                        }
                    }

                    next = TouchMeta(next with { Messages = msgs }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.DecisionPinned:
                if (ev.DecisionPinned?.Decision is not null)
                {
                    var d = ev.DecisionPinned.Decision;
                    var rec = new DecisionRecord
                    {
                        Id = d.Id,
                        ThreadId = d.ThreadId,
                        MessageId = d.MessageId,
                        What = d.What,
                        Why = d.Why,
                        Who = d.Who,
                        At = d.At,
                    };
                    next = TouchMeta(next with { Decisions = ProtoConverters.Upsert(next.Decisions, rec, x => x.Id == rec.Id) }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.ThreadRenamed:
                if (ev.ThreadRenamed?.Thread is not null)
                {
                    var thread = next.Thread is null
                        ? ProtoConverters.FromThread(ev.ThreadRenamed.Thread)
                        : next.Thread with { Title = ev.ThreadRenamed.Thread.Title };
                    next = TouchMeta(next with { Thread = thread }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.ThreadStatus:
                if (ev.ThreadStatus?.Thread is not null)
                {
                    var t = ev.ThreadStatus.Thread;
                    var thread = next.Thread is null
                        ? ProtoConverters.FromThread(t)
                        : next.Thread with { Status = ProtoEnumName.Get(t.Status), WaitingReason = t.WaitingReason };
                    next = TouchMeta(next with
                    {
                        Thread = thread,
                        Waiting = t.Status != ThreadStatus.Waiting ? null : next.Waiting,
                        Interrupted = t.Status != ThreadStatus.Interrupted ? null : next.Interrupted,
                    }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.ThreadInterrupted:
                if (ev.ThreadInterrupted is not null)
                {
                    var thread = next.Thread is not null
                        ? next.Thread with { Status = ProtoEnumName.Get(ThreadStatus.Interrupted), WaitingReason = string.Empty }
                        : null;
                    var lastTurn = next.LastTurn;
                    if (next.RunningTurn is not null)
                    {
                        lastTurn = next.RunningTurn with { State = ProtoEnumName.Get(TurnState.Interrupted) };
                    }

                    next = TouchMeta(next with
                    {
                        Interrupted = new InterruptedState
                        {
                            Confirmed = ProtoConverters.ToStrings(ev.ThreadInterrupted.Confirmed),
                            Uncertain = ProtoConverters.ToStrings(ev.ThreadInterrupted.Uncertain),
                        },
                        Thread = thread,
                        LastTurn = lastTurn,
                        RunningTurn = null,
                        Waiting = null,
                        PendingQuestion = null,
                    }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.ThreadMovedToProject:
                if (ev.ThreadMovedToProject?.Thread is not null)
                {
                    var t = ev.ThreadMovedToProject.Thread;
                    var thread = next.Thread is null
                        ? ProtoConverters.FromThread(t)
                        : next.Thread with
                        {
                            ProjectId = t.ProjectId,
                            Visibility = ProtoEnumName.Get(t.Visibility),
                            Title = !string.IsNullOrEmpty(t.Title) ? t.Title : next.Thread.Title,
                        };
                    next = TouchMeta(next with { Thread = thread }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.ReleaseSignoffRequested:
                if (ev.ReleaseSignoffRequested?.Request is not null)
                {
                    var rec = ProtoConverters.FromSignOff(ev.ReleaseSignoffRequested.Request);
                    next = TouchMeta(next with { Signoffs = ProtoConverters.Upsert(next.Signoffs, rec, s => s.RequestId == rec.RequestId) }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.ReleaseSignoffUpdated:
                if (ev.ReleaseSignoffUpdated?.Request is not null)
                {
                    var rec = ProtoConverters.FromSignOff(ev.ReleaseSignoffUpdated.Request);
                    next = TouchMeta(next with { Signoffs = ProtoConverters.Upsert(next.Signoffs, rec, s => s.RequestId == rec.RequestId) }, ev);
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            default:
                return next with { LastOutcome = ReducerOutcome.UnknownEvent };
        }
    }

    private static ThreadState ApplyJobEvent(ThreadState next, Event ev, BuildJobPayload? payload, string kind)
    {
        if (payload is not null)
        {
            BuildJobRecord? existing = payload.Job is not null
                ? next.Jobs.FirstOrDefault(j => j.Id == payload.Job.Id)
                : null;
            var rec = ProtoConverters.ApplyBuildJobPayload(existing, payload, kind);
            next = TouchMeta(next with { Jobs = ProtoConverters.Upsert(next.Jobs, rec, j => j.Id == rec.Id) }, ev);
        }

        return next with { LastOutcome = ReducerOutcome.Applied };
    }

    private static ThreadState ApplySideEffectEvent(ThreadState next, Event ev, SideEffectPayload? payload)
    {
        if (payload?.SideEffect is not null)
        {
            var rec = FromSideEffect(payload.SideEffect);
            next = TouchMeta(next with { SideEffects = ProtoConverters.Upsert(next.SideEffects, rec, x => x.Id == rec.Id) }, ev);
        }

        return next with { LastOutcome = ReducerOutcome.Applied };
    }

    private static ImmutableArray<AgentToolState> UpsertTool(ImmutableArray<AgentToolState> tools, AgentTool t)
    {
        for (var i = 0; i < tools.Length; i++)
        {
            if (tools[i].CallId == t.CallId)
            {
                var cur = tools[i];
                return tools.SetItem(i, cur with
                {
                    TurnId = !string.IsNullOrEmpty(t.TurnId) ? t.TurnId : cur.TurnId,
                    Tool = !string.IsNullOrEmpty(t.Tool) ? t.Tool : cur.Tool,
                    Title = !string.IsNullOrEmpty(t.Title) ? t.Title : cur.Title,
                    InputSummary = !string.IsNullOrEmpty(t.InputSummary) ? t.InputSummary : cur.InputSummary,
                    OutputSummary = !string.IsNullOrEmpty(t.OutputSummary) ? t.OutputSummary : cur.OutputSummary,
                    State = !string.IsNullOrEmpty(t.State) ? t.State : cur.State,
                    ExitCode = t.HasExitCode ? t.ExitCode : cur.ExitCode,
                });
            }
        }

        return tools.Add(new AgentToolState
        {
            TurnId = t.TurnId,
            CallId = t.CallId,
            Tool = t.Tool,
            Title = t.Title,
            InputSummary = t.InputSummary,
            OutputSummary = t.OutputSummary,
            State = t.State,
            ExitCode = ProtoConverters.Opt(t.HasExitCode, t.ExitCode),
        });
    }

    private static ImmutableArray<ApprovalState> UpsertApproval(ImmutableArray<ApprovalState> list, ApprovalPayload a)
    {
        var rec = new ApprovalState
        {
            ApprovalId = a.ApprovalId,
            Category = a.Category,
            State = a.State,
            FeishuInstance = a.FeishuInstance,
            Deadline = ProtoConverters.Opt(a.HasDeadline, a.Deadline),
            Summary = a.Summary,
        };
        return ProtoConverters.Upsert(list, rec, x => x.ApprovalId == rec.ApprovalId);
    }

    private static ImmutableArray<string> RemoveString(ImmutableArray<string> list, string value)
    {
        if (string.IsNullOrEmpty(value) || list.IsEmpty)
        {
            return list;
        }

        return ProtoConverters.RemoveWhere(list, s => string.Equals(s, value, StringComparison.Ordinal));
    }
}
