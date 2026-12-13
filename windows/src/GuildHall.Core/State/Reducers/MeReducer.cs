// Canonical pure immutable reducer for topic `me` (matching backend/internal/stream/reducers/me.go)
// plus InboxReducer projection for P09 Inbox & P30 Notifications.

using System.Collections.Immutable;
using System.Text.Json.Serialization;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;

namespace GuildHall.Core.State.Reducers;

/// <summary>Canonical immutable reducer state for topic <c>me</c>.</summary>
public sealed record MeState : ITopicState
{
    [JsonPropertyName("topic")] public string Topic { get; init; } = "me";
    [JsonPropertyName("last_seq")] public long LastSeq { get; init; }
    [JsonPropertyName("has_snapshot")] public bool HasSnapshot { get; init; }
    [JsonPropertyName("needs_resync")] public bool NeedsResync { get; init; }
    [JsonPropertyName("resync_reason")] public string ResyncReason { get; init; } = string.Empty;
    [JsonPropertyName("resync_from_seq")] public long ResyncFromSeq { get; init; }
    [JsonPropertyName("last_outcome")] public string LastOutcome { get; init; } = ReducerOutcome.None;

    [JsonPropertyName("member")] public MemberRecord? Member { get; init; }
    [JsonPropertyName("notifications")] public ImmutableArray<NotificationRecord> Notifications { get; init; } = ImmutableArray<NotificationRecord>.Empty;
    [JsonPropertyName("unread")] public int Unread { get; init; }
    [JsonPropertyName("my_jobs")] public ImmutableArray<BuildJobRecord> MyJobs { get; init; } = ImmutableArray<BuildJobRecord>.Empty;
    [JsonPropertyName("my_threads")] public ImmutableArray<ThreadRecord> MyThreads { get; init; } = ImmutableArray<ThreadRecord>.Empty;
    [JsonPropertyName("settings")] public ImmutableArray<SettingRecord> Settings { get; init; } = ImmutableArray<SettingRecord>.Empty;
    [JsonPropertyName("privacy")] public PrivacyRecord? Privacy { get; init; }
    [JsonPropertyName("signoff_cards")] public ImmutableArray<SignOffRequestRecord> SignoffCards { get; init; } = ImmutableArray<SignOffRequestRecord>.Empty;
    [JsonPropertyName("pending_transfer")] public OwnershipTransferRecord? PendingTransfer { get; init; }
    [JsonPropertyName("feature_flags")] public ImmutableDictionary<string, bool> FeatureFlags { get; init; } = ImmutableDictionary<string, bool>.Empty;
    [JsonPropertyName("routed_alerts")] public ImmutableArray<AlertRoutedRecord> RoutedAlerts { get; init; } = ImmutableArray<AlertRoutedRecord>.Empty;
    [JsonPropertyName("diagnostics_count")] public int DiagnosticsCount { get; init; }
    [JsonPropertyName("needs_member_refresh")] public bool NeedsMemberRefresh { get; init; }

    public static MeState Initial() => new() { Topic = "me" };

    internal MeState WithBase(BaseState b) => this with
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

/// <summary>Pure immutable reducer for topic <c>me</c>.</summary>
public static class MeReducer
{
    public static MeState Reduce(MeState prev, ServerFrame? frame)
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
            ServerFrame.FrameOneofCase.Resync => prev.WithBase(ReducerGate.ApplyResync(((ITopicState)prev).ProtocolBase, frame.Resync, TopicKind.Me)),
            _ => prev with { LastOutcome = ReducerOutcome.Ignored },
        };
    }

    private static NotificationRecord FromNotification(Notification? n) => n is null
        ? new NotificationRecord()
        : new NotificationRecord
        {
            Id = n.Id,
            Kind = n.Kind,
            Ref = n.Ref,
            State = ProtoEnumName.Get(n.State),
            HeldUntil = ProtoConverters.Opt(n.HasHeldUntil, n.HeldUntil),
            At = n.At,
            TitleKey = n.TitleKey,
            Params = ProtoConverters.ToStringMap(n.Params),
            Link = n.Link,
        };

    private static SettingRecord FromSetting(Setting? s) => s is null
        ? new SettingRecord()
        : new SettingRecord
        {
            Key = s.Key,
            Scope = ProtoEnumName.Get(s.Scope),
            ValueJson = s.ValueJson,
            DefaultJson = s.DefaultJson,
            IsSet = s.IsSet,
            Version = s.Version,
            UpdatedBy = s.UpdatedBy,
            UpdatedAt = ProtoConverters.Opt(s.HasUpdatedAt, s.UpdatedAt),
            EditRole = s.EditRole,
        };

    private static MeState ReduceSnapshot(MeState prev, Snapshot? snap)
    {
        if (snap is null || !ReducerGate.CheckTopicMatch(prev.Topic, snap.Topic, TopicKind.Me))
        {
            return prev with { LastOutcome = ReducerOutcome.IgnoredTopic };
        }

        if (snap.StateCase != Snapshot.StateOneofCase.Me || snap.Me is null)
        {
            return prev with { LastOutcome = ReducerOutcome.Ignored };
        }

        var data = snap.Me;
        return MeState.Initial().WithBase(ReducerGate.ResetForSnapshot(snap.Topic, snap.Seq)) with
        {
            Member = ProtoConverters.FromMember(data.Member),
            Notifications = data.Notifications.Select(FromNotification).ToImmutableArray(),
            Unread = data.Unread,
            MyJobs = data.MyJobs.Select(ProtoConverters.FromBuildJob).ToImmutableArray(),
            Settings = data.Settings.Select(FromSetting).ToImmutableArray(),
            Privacy = PrivacyRecord.FromProto(data.Privacy),
            SignoffCards = data.SignoffCards.Select(ProtoConverters.FromSignOff).ToImmutableArray(),
            PendingTransfer = ProtoConverters.FromOwnershipTransfer(data.PendingTransfer),
        };
    }

    private static MeState UpsertNotification(MeState state, NotificationRecord rec)
    {
        var unreadState = ProtoEnumName.Get(NotificationState.Unread);
        var list = state.Notifications;
        var unread = state.Unread;

        for (var i = 0; i < list.Length; i++)
        {
            if (list[i].Id == rec.Id)
            {
                var wasUnread = list[i].State == unreadState;
                var isUnread = rec.State == unreadState;
                list = list.SetItem(i, rec);
                if (wasUnread && !isUnread && unread > 0)
                {
                    unread--;
                }
                else if (!wasUnread && isUnread)
                {
                    unread++;
                }

                return state with { Notifications = list, Unread = unread };
            }
        }

        list = list.Add(rec);
        if (rec.State == unreadState)
        {
            unread++;
        }

        return state with { Notifications = list, Unread = unread };
    }

    private static MeState ReduceEvent(MeState prev, Event ev)
    {
        var (proceed, nextBase) = ReducerGate.EvaluateEvent(((ITopicState)prev).ProtocolBase, ev, TopicKind.Me);
        var next = prev.WithBase(nextBase);
        if (!proceed)
        {
            return next;
        }

        switch (ev.PayloadCase)
        {
            case Event.PayloadOneofCase.PrivacyNoticePublished:
                if (ev.PrivacyNoticePublished is not null)
                {
                    var cur = next.Privacy ?? new PrivacyRecord();
                    var newVer = ev.PrivacyNoticePublished.Version;
                    next = next with
                    {
                        Privacy = cur with { CurrentVersion = newVer, NeedsAck = cur.AckedVersion < newVer },
                    };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.PrivacyAcked:
                if (ev.PrivacyAcked is not null)
                {
                    if (next.Member is null ||
                        string.IsNullOrEmpty(ev.PrivacyAcked.MemberId) ||
                        ev.PrivacyAcked.MemberId == next.Member.Id)
                    {
                        var cur = next.Privacy ?? new PrivacyRecord();
                        var acked = Math.Max(cur.AckedVersion, ev.PrivacyAcked.Version);
                        next = next with
                        {
                            Privacy = cur with { AckedVersion = acked, NeedsAck = acked < cur.CurrentVersion },
                        };
                    }
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.AlertRouted:
                if (ev.AlertRouted is not null)
                {
                    var rec = new AlertRoutedRecord
                    {
                        AlertId = ev.AlertRouted.AlertId,
                        EscalationLevel = ev.AlertRouted.EscalationLevel,
                    };
                    next = next with { RoutedAlerts = ProtoConverters.Upsert(next.RoutedAlerts, rec, x => x.AlertId == rec.AlertId) };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.DiagnosticsChanged:
                if (ev.DiagnosticsChanged is not null)
                {
                    next = next with { DiagnosticsCount = ev.DiagnosticsChanged.Count };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.SigningCard:
                if (ev.SigningCard?.Request is not null)
                {
                    var rec = ProtoConverters.FromSignOff(ev.SigningCard.Request);
                    next = next with { SignoffCards = ProtoConverters.Upsert(next.SignoffCards, rec, s => s.RequestId == rec.RequestId) };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.ReleaseSignoffRequested:
                if (ev.ReleaseSignoffRequested?.Request is not null)
                {
                    var rec = ProtoConverters.FromSignOff(ev.ReleaseSignoffRequested.Request);
                    next = next with { SignoffCards = ProtoConverters.Upsert(next.SignoffCards, rec, s => s.RequestId == rec.RequestId) };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.ReleaseSignoffUpdated:
                if (ev.ReleaseSignoffUpdated?.Request is not null)
                {
                    var rec = ProtoConverters.FromSignOff(ev.ReleaseSignoffUpdated.Request);
                    next = next with { SignoffCards = ProtoConverters.Upsert(next.SignoffCards, rec, s => s.RequestId == rec.RequestId) };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.NotificationAdded:
                if (ev.NotificationAdded?.Notification is not null)
                {
                    next = UpsertNotification(next, FromNotification(ev.NotificationAdded.Notification));
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.NotificationUpdated:
                if (ev.NotificationUpdated?.Notification is not null)
                {
                    next = UpsertNotification(next, FromNotification(ev.NotificationUpdated.Notification));
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.FlagsChanged:
                if (ev.FlagsChanged is not null)
                {
                    next = next with { FeatureFlags = ProtoConverters.ToBoolMap(ev.FlagsChanged.Flags) };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.RoleGranted:
                if (ev.RoleGranted?.Grant is not null)
                {
                    var grant = ProtoConverters.FromRoleGrant(ev.RoleGranted.Grant);
                    var member = next.Member;
                    if (member is not null)
                    {
                        member = member with
                        {
                            Roles = ProtoConverters.Upsert(member.Roles, grant, g => g.CanonicalKey == grant.CanonicalKey),
                        };
                    }

                    next = next with { Member = member, NeedsMemberRefresh = true };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.RoleRevoked:
                if (ev.RoleRevoked?.Grant is not null)
                {
                    var key = ProtoConverters.FromRoleGrant(ev.RoleRevoked.Grant).CanonicalKey;
                    var member = next.Member;
                    if (member is not null)
                    {
                        member = member with
                        {
                            Roles = ProtoConverters.RemoveWhere(member.Roles, g => g.CanonicalKey == key),
                        };
                    }

                    next = next with { Member = member, NeedsMemberRefresh = true };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.OwnershipTransferStarted:
                if (ev.OwnershipTransferStarted is not null)
                {
                    next = next with { PendingTransfer = ProtoConverters.FromOwnershipTransfer(ev.OwnershipTransferStarted.Transfer) };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.OwnershipTransferred:
                if (ev.OwnershipTransferred is not null)
                {
                    var tr = ProtoConverters.FromOwnershipTransfer(ev.OwnershipTransferred.Transfer);
                    var member = next.Member;
                    if (member is not null && tr is not null)
                    {
                        if (tr.To is not null && tr.To.MemberId == member.Id)
                        {
                            member = member with { IsOwner = true };
                        }
                        else if (tr.From is not null && tr.From.MemberId == member.Id)
                        {
                            member = member with { IsOwner = false };
                        }
                    }

                    next = next with { PendingTransfer = tr, Member = member };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.SettingChanged:
                if (ev.SettingChanged is not null)
                {
                    var sc = ev.SettingChanged;
                    var scope = ProtoEnumName.Get(sc.Scope);
                    var settings = next.Settings;
                    var found = false;
                    for (var i = 0; i < settings.Length; i++)
                    {
                        if (settings[i].Key == sc.Key && settings[i].Scope == scope)
                        {
                            settings = settings.SetItem(i, settings[i] with
                            {
                                ValueJson = sc.NewJson,
                                IsSet = true,
                                Version = sc.Version,
                                UpdatedBy = sc.By,
                                UpdatedAt = ev.At,
                            });
                            found = true;
                            break;
                        }
                    }

                    if (!found)
                    {
                        settings = settings.Add(new SettingRecord
                        {
                            Key = sc.Key,
                            Scope = scope,
                            ValueJson = sc.NewJson,
                            IsSet = true,
                            Version = sc.Version,
                            UpdatedBy = sc.By,
                            UpdatedAt = ev.At,
                        });
                    }

                    next = next with { Settings = settings };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.BuildJobQueued:
                return ApplyMyJobEvent(next, ev.BuildJobQueued, "build.job.queued");

            case Event.PayloadOneofCase.BuildJobPosition:
                return ApplyMyJobEvent(next, ev.BuildJobPosition, "build.job.position");

            case Event.PayloadOneofCase.BuildJobStarted:
                return ApplyMyJobEvent(next, ev.BuildJobStarted, "build.job.started");

            case Event.PayloadOneofCase.BuildJobProgress:
                return ApplyMyJobEvent(next, ev.BuildJobProgress, "build.job.progress");

            case Event.PayloadOneofCase.BuildJobEnded:
                return ApplyMyJobEvent(next, ev.BuildJobEnded, "build.job.ended");

            case Event.PayloadOneofCase.BuildJobRouted:
                if (ev.BuildJobRouted is not null)
                {
                    var jobs = next.MyJobs;
                    for (var i = 0; i < jobs.Length; i++)
                    {
                        if (jobs[i].Id == ev.BuildJobRouted.JobId)
                        {
                            jobs = jobs.SetItem(i, ProtoConverters.ApplyBuildJobRouted(jobs[i], ev.BuildJobRouted));
                            break;
                        }
                    }

                    next = next with { MyJobs = jobs };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            case Event.PayloadOneofCase.ThreadUpdated:
                if (ev.ThreadUpdated?.Thread is not null)
                {
                    var t = ProtoConverters.FromThread(ev.ThreadUpdated.Thread)!;
                    next = next with { MyThreads = ProtoConverters.Upsert(next.MyThreads, t, x => x.Id == t.Id) };
                }

                return next with { LastOutcome = ReducerOutcome.Applied };

            default:
                return next with { LastOutcome = ReducerOutcome.UnknownEvent };
        }
    }

    private static MeState ApplyMyJobEvent(MeState next, BuildJobPayload? payload, string kind)
    {
        if (payload is not null)
        {
            BuildJobRecord? existing = payload.Job is not null
                ? next.MyJobs.FirstOrDefault(j => j.Id == payload.Job.Id)
                : null;
            var rec = ProtoConverters.ApplyBuildJobPayload(existing, payload, kind);
            next = next with { MyJobs = ProtoConverters.Upsert(next.MyJobs, rec, j => j.Id == rec.Id) };
        }

        return next with { LastOutcome = ReducerOutcome.Applied };
    }
}

/// <summary>Projected Inbox slice derived purely from <see cref="MeState"/> (P09 Inbox / P30 Notifications).</summary>
public sealed record InboxState(
    int UnreadCount,
    ImmutableArray<NotificationRecord> Notifications,
    ImmutableArray<SignOffRequestRecord> PendingSignoffs,
    ImmutableArray<AlertRoutedRecord> RoutedAlerts);

/// <summary>Pure inbox view reducer/projector over <c>me</c> stream frames.</summary>
public static class InboxReducer
{
    public static InboxState Project(MeState meState)
    {
        var pendingSignOffState = ProtoEnumName.Get(SignOffState.Pending);
        return new InboxState(
            meState.Unread,
            meState.Notifications.OrderByDescending(static n => n.At).ToImmutableArray(),
            meState.SignoffCards.Where(s => s.State == pendingSignOffState).ToImmutableArray(),
            meState.RoutedAlerts);
    }

    public static (MeState Me, InboxState Inbox) Reduce(MeState prev, ServerFrame? frame)
    {
        var next = MeReducer.Reduce(prev, frame);
        return (next, Project(next));
    }
}
