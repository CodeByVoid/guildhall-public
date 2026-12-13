// Deterministic in-memory fake IWorkspaceRpcClient for xUnit ViewModel tests
// and offline previews across WP-152..WP-155 (P02–P09, P12, P16, P22, P29, P30).

using System.Collections.Immutable;
using System.Text;
using System.Text.Json;
using Google.Protobuf;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.Rpc;
using GuildHall.Core.State.Reducers;
using ProtoBacklogItem = GuildHall.Core.Gen.V1.BacklogItem;
using ProtoBoardCard = GuildHall.Core.Gen.V1.BoardCard;

namespace GuildHall.Core.ViewModels.Workspace;

/// <summary>Deterministic thread-safe in-memory fake of <see cref="IWorkspaceRpcClient"/> for testing.</summary>
public sealed class FakeWorkspaceRpcClient : IWorkspaceRpcClient
{
    private readonly IGuildClock _clock;
    private readonly object _gate = new();
    private long _counter;
    private long _fencingCounter = 10;

    public FakeWorkspaceRpcClient(IGuildClock? clock = null, string callerMemberId = "mem_tester")
    {
        _clock = clock ?? SystemGuildClock.Instance;
        CallerMemberId = callerMemberId;
    }

    public string CallerMemberId { get; set; }
    public List<ProjectRecord> Projects { get; } = new();
    public Dictionary<string, ProjectOverviewRecord> Overviews { get; } = new(StringComparer.Ordinal);
    public List<ThreadRecord> Threads { get; } = new();
    public Dictionary<string, List<MessageRecord>> MessagesByThread { get; } = new(StringComparer.Ordinal);
    public Dictionary<string, CatchUpCardState> CatchUpsByThread { get; } = new(StringComparer.Ordinal);
    public Dictionary<string, List<DecisionRecord>> DecisionsByThread { get; } = new(StringComparer.Ordinal);
    public Dictionary<string, SideEffectRecord> SideEffects { get; } = new(StringComparer.Ordinal);
    public Dictionary<string, SignOffRequestRecord> SignOffs { get; } = new(StringComparer.Ordinal);
    public Dictionary<string, RunRecord> Runs { get; } = new(StringComparer.Ordinal);
    public Dictionary<string, List<RunStepRecord>> RunSteps { get; } = new(StringComparer.Ordinal);
    public List<BuildJobRecord> QueueJobs { get; } = new();
    public QueueStatusState QueueStatus { get; set; } = new();
    public Dictionary<string, byte[]> JobLogs { get; } = new(StringComparer.Ordinal);
    public List<WorkspaceBranchLock> BranchLocks { get; } = new();
    public Dictionary<string, List<TakeoverAuditEntry>> TakeoverAudit { get; } = new(StringComparer.Ordinal);
    public List<BacklogItemRecord> BacklogItems { get; } = new();
    public List<SearchHitRecord> SearchHits { get; } = new();
    public List<PaletteCommandRecord> Commands { get; } = new();
    public List<NotificationRecord> Notifications { get; } = new();
    public List<NotificationPreferenceRecord> Preferences { get; } = new(NotificationPreferenceRecord.Defaults);
    public List<TwoPersonRequestRecord> TwoPersonRequests { get; } = new();
    public Dictionary<string, HandoverRecord> Handovers { get; } = new(StringComparer.Ordinal);
    public OwnershipTransferRecord? PendingTransfer { get; set; }
    public long? FocusUntilMs { get; set; }

    // Recorded call counters / payloads for verification in xUnit tests
    public List<CreateThreadRequest> RecordedCreateThreadRequests { get; } = new();
    public List<(string ThreadId, long CapMicro)> RecordedBudgetSaves { get; } = new();
    public List<SendMessageRequest> RecordedSendMessages { get; } = new();
    public List<(string MessageId, string Text)> RecordedEdits { get; } = new();
    public List<string> RecordedWithdrawals { get; } = new();
    public List<(string ThreadId, string TurnId)> RecordedStopTurns { get; } = new();
    public List<string> RecordedCancelledJobs { get; } = new();
    public List<(string ItemId, string Column, long ExpectedVersion)> RecordedCardMoves { get; } = new();
    public List<(string ItemId, string Field, SyncChoice Choice)> RecordedConflictResolutions { get; } = new();

    public Exception? NextError { get; set; }

    private void ThrowIfConfigured()
    {
        if (NextError is { } err)
        {
            NextError = null;
            throw err;
        }
    }

    public Task<IReadOnlyList<ProjectRecord>> ListProjectsAsync(string query = "", bool includeArchived = false, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            IEnumerable<ProjectRecord> seq = Projects;
            if (!includeArchived)
            {
                seq = seq.Where(static p => !string.Equals(p.Stage, "archived", StringComparison.OrdinalIgnoreCase));
            }

            if (!string.IsNullOrWhiteSpace(query))
            {
                var q = query.Trim();
                seq = seq.Where(p => p.Name.Contains(q, StringComparison.OrdinalIgnoreCase) || p.Id.Contains(q, StringComparison.OrdinalIgnoreCase));
            }

            return Task.FromResult<IReadOnlyList<ProjectRecord>>(seq.ToArray());
        }
    }

    public Task<ProjectRecord> CreateProjectAsync(CreateProjectRequest request, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            var id = $"prj_fake_{Interlocked.Increment(ref _counter)}";
            var rec = new ProjectRecord
            {
                Id = id,
                OrganizationId = string.IsNullOrEmpty(request.OrganizationId) ? "org_1" : request.OrganizationId,
                Name = request.Name,
                Stage = "active",
                DefaultBackend = string.IsNullOrEmpty(request.DefaultBackend) ? "hermes" : request.DefaultBackend,
                FeishuGroupId = request.FeishuGroupId,
                DepartmentId = request.DepartmentId,
                RepositoryIds = string.IsNullOrEmpty(request.RepositoryUrl)
                    ? ImmutableArray<string>.Empty
                    : ImmutableArray.Create($"repo_{id}"),
                CreatedAt = _clock.UtcNowMs(),
                Version = 1,
            };
            Projects.Add(rec);
            return Task.FromResult(rec);
        }
    }

    public Task<ProjectOverviewRecord> GetProjectOverviewAsync(string projectId, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            if (Overviews.TryGetValue(projectId, out var existing))
            {
                return Task.FromResult(existing);
            }

            var proj = Projects.FirstOrDefault(p => p.Id == projectId) ?? new ProjectRecord { Id = projectId, Name = projectId };
            var threads = Threads.Where(t => t.ProjectId == projectId).ToArray();
            var jobs = QueueJobs.Where(j => j.ProjectId == projectId && BuildJobPresentation.IsActiveState(j.State)).ToArray();
            var backlog = BacklogItems.Where(b => b.ProjectId == projectId).ToArray();
            var overview = new ProjectOverviewRecord(
                Project: proj,
                OpenThreads: threads.Length,
                RunningTurns: threads.Count(t => t.Status == ProtoEnumName.Get(ThreadStatus.Running)),
                QueuedJobs: jobs.Length,
                OpenBacklogItems: backlog.Length,
                MissingDocuments: 0,
                RecentThreadIds: threads.Select(static t => t.Id).ToImmutableArray(),
                SpendMicro: 0,
                CapMicro: null,
                Members: ImmutableArray<ProjectMemberSummary>.Empty);
            return Task.FromResult(overview);
        }
    }

    public Task<IReadOnlyList<ThreadRecord>> ListThreadsAsync(string projectId = "", bool privateOnly = false, string query = "", CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            var privateVis = ProtoEnumName.Get(ThreadVisibility.Private);
            IEnumerable<ThreadRecord> seq = Threads;
            if (!string.IsNullOrEmpty(projectId)) seq = seq.Where(t => t.ProjectId == projectId);
            if (privateOnly) seq = seq.Where(t => t.Visibility == privateVis && (string.IsNullOrEmpty(t.CreatorId) || t.CreatorId == CallerMemberId));
            if (!string.IsNullOrWhiteSpace(query)) seq = seq.Where(t => t.Title.Contains(query, StringComparison.OrdinalIgnoreCase));
            return Task.FromResult<IReadOnlyList<ThreadRecord>>(seq.ToArray());
        }
    }

    public Task<(ThreadRecord Thread, CatchUpCardState? CatchUp, IReadOnlyList<DecisionRecord> Decisions)> GetThreadAsync(string threadId, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            var thr = Threads.FirstOrDefault(t => t.Id == threadId) ?? new ThreadRecord { Id = threadId, Title = threadId };
            CatchUpsByThread.TryGetValue(threadId, out var catchUp);
            var decisions = DecisionsByThread.TryGetValue(threadId, out var dList) ? dList.ToArray() : Array.Empty<DecisionRecord>();
            return Task.FromResult((thr, catchUp, (IReadOnlyList<DecisionRecord>)decisions));
        }
    }

    public Task<(ThreadRecord Thread, MessageRecord? FirstMessage)> CreateThreadAsync(CreateThreadRequest request, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            RecordedCreateThreadRequests.Add(request);
            var n = Interlocked.Increment(ref _counter);
            var now = _clock.UtcNowMs();
            var thread = new ThreadRecord
            {
                Id = $"thr_fake_{n}",
                ProjectId = request.HasProjectId ? request.ProjectId : string.Empty,
                Visibility = ProtoEnumName.Get(request.Visibility),
                CreatorId = CallerMemberId,
                Title = request.Title,
                Status = ProtoEnumName.Get(ThreadStatus.Idle),
                BackendOverride = request.BackendOverride,
                RepositoryId = request.RepositoryId,
                LastSeq = request.FirstMessage is not null ? 1 : 0,
                CreatedAt = now,
                UpdatedAt = now,
            };
            Threads.Insert(0, thread);

            MessageRecord? first = null;
            if (request.FirstMessage is not null)
            {
                first = new MessageRecord
                {
                    Id = $"msg_first_{n}",
                    ThreadId = thread.Id,
                    Seq = 1,
                    SenderId = CallerMemberId,
                    ClientMsgId = request.FirstMessage.ClientMsgId,
                    Kind = ProtoEnumName.Get(MessageKind.Prompt),
                    Mode = ProtoEnumName.Get(request.FirstMessage.Mode),
                    State = ProtoEnumName.Get(MessageState.Queued),
                    Text = request.FirstMessage.Text,
                    CreatedAt = now,
                };
                MessagesByThread[thread.Id] = new List<MessageRecord> { first };
            }

            return Task.FromResult((thread, first));
        }
    }

    public Task SaveThreadBudgetAsync(string threadId, long capMicro, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            RecordedBudgetSaves.Add((threadId, capMicro));
            var idx = Threads.FindIndex(t => t.Id == threadId);
            if (idx >= 0)
            {
                Threads[idx] = Threads[idx] with { BudgetCapMicro = capMicro };
            }

            return Task.CompletedTask;
        }
    }

    public Task<(MessageRecord Message, int QueuePosition)> SendMessageAsync(SendMessageRequest request, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            RecordedSendMessages.Add(request);
            if (!MessagesByThread.TryGetValue(request.Thread, out var list))
            {
                list = new List<MessageRecord>();
                MessagesByThread[request.Thread] = list;
            }

            var existing = list.FirstOrDefault(m => !string.IsNullOrEmpty(request.ClientMsgId) && m.ClientMsgId == request.ClientMsgId);
            if (existing is not null)
            {
                throw new GuildRpcException(
                    ConnectCode.AlreadyExists,
                    "Duplicate client_msg_id",
                    new ErrorDetail { Reason = GuildErrorReason.ClientMsgId },
                    409);
            }

            var n = Interlocked.Increment(ref _counter);
            var msg = new MessageRecord
            {
                Id = $"msg_{n}",
                ThreadId = request.Thread,
                Seq = list.Count + 1,
                SenderId = CallerMemberId,
                ClientMsgId = request.ClientMsgId,
                Kind = ProtoEnumName.Get(MessageKind.Prompt),
                Mode = ProtoEnumName.Get(request.Mode),
                State = request.Mode == MessageMode.Steer
                    ? ProtoEnumName.Get(MessageState.InTurn)
                    : ProtoEnumName.Get(MessageState.Queued),
                Text = request.Text,
                CreatedAt = _clock.UtcNowMs(),
                ReplyToId = request.ReplyToId,
            };
            list.Add(msg);
            var queuePos = list.Count(m => m.State == ProtoEnumName.Get(MessageState.Queued));
            return Task.FromResult((msg, queuePos));
        }
    }

    public Task<MessageRecord> EditQueuedMessageAsync(string messageId, string text, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            RecordedEdits.Add((messageId, text));
            foreach (var list in MessagesByThread.Values)
            {
                var idx = list.FindIndex(m => m.Id == messageId);
                if (idx >= 0)
                {
                    list[idx] = list[idx] with { Text = text };
                    return Task.FromResult(list[idx]);
                }
            }

            return Task.FromResult(new MessageRecord { Id = messageId, Text = text, State = ProtoEnumName.Get(MessageState.Queued) });
        }
    }

    public Task<MessageRecord> WithdrawQueuedMessageAsync(string messageId, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            RecordedWithdrawals.Add(messageId);
            var withdrawn = ProtoEnumName.Get(MessageState.Withdrawn);
            foreach (var list in MessagesByThread.Values)
            {
                var idx = list.FindIndex(m => m.Id == messageId);
                if (idx >= 0)
                {
                    list[idx] = list[idx] with { State = withdrawn };
                    return Task.FromResult(list[idx]);
                }
            }

            return Task.FromResult(new MessageRecord { Id = messageId, State = withdrawn });
        }
    }

    public Task StopTurnAsync(string threadId, string turnId, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            RecordedStopTurns.Add((threadId, turnId));
            return Task.CompletedTask;
        }
    }

    public Task<string> ContinueThreadAsync(string threadId, string? note = null, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        return Task.FromResult($"trn_cont_{Interlocked.Increment(ref _counter)}");
    }

    public Task<string> RestartThreadAsync(string threadId, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        return Task.FromResult($"trn_rst_{Interlocked.Increment(ref _counter)}");
    }

    public Task<SideEffectRecord> ResolveSideEffectAsync(string sideEffectId, SideEffectAction action, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            var newState = action switch
            {
                SideEffectAction.CheckedDone => ProtoEnumName.Get(SideEffectState.Confirmed),
                SideEffectAction.Discard => ProtoEnumName.Get(SideEffectState.Discarded),
                _ => ProtoEnumName.Get(SideEffectState.Planned),
            };
            var current = SideEffects.TryGetValue(sideEffectId, out var existing)
                ? existing
                : new SideEffectRecord { Id = sideEffectId };
            var updated = current with
            {
                State = newState,
                ResolvedBy = CallerMemberId,
                Resolution = action.ToString(),
                UpdatedAt = _clock.UtcNowMs(),
            };
            SideEffects[sideEffectId] = updated;
            return Task.FromResult(updated);
        }
    }

    public Task<MessageRecord> AddCommentAsync(string threadId, string text, string replyToId = "", CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            var msg = new MessageRecord
            {
                Id = $"cmt_{Interlocked.Increment(ref _counter)}",
                ThreadId = threadId,
                SenderId = CallerMemberId,
                Kind = ProtoEnumName.Get(MessageKind.Comment),
                State = ProtoEnumName.Get(MessageState.Posted),
                Text = text,
                ReplyToId = replyToId,
                CreatedAt = _clock.UtcNowMs(),
            };
            if (!MessagesByThread.TryGetValue(threadId, out var list))
            {
                list = new List<MessageRecord>();
                MessagesByThread[threadId] = list;
            }

            list.Add(msg);
            return Task.FromResult(msg);
        }
    }

    public Task<IReadOnlyList<ReactionState>> ReactAsync(string messageId, string emoji, bool remove = false, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        var list = remove
            ? Array.Empty<ReactionState>()
            : new[] { new ReactionState { Emoji = emoji, MemberIds = ImmutableArray.Create(CallerMemberId) } };
        return Task.FromResult<IReadOnlyList<ReactionState>>(list);
    }

    public Task<DecisionRecord> PinDecisionAsync(string threadId, string messageId, string what, string why, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            var rec = new DecisionRecord
            {
                Id = $"dec_{Interlocked.Increment(ref _counter)}",
                ThreadId = threadId,
                MessageId = messageId,
                What = what,
                Why = why,
                Who = CallerMemberId,
                At = _clock.UtcNowMs(),
            };
            if (!DecisionsByThread.TryGetValue(threadId, out var list))
            {
                list = new List<DecisionRecord>();
                DecisionsByThread[threadId] = list;
            }

            list.Add(rec);
            return Task.FromResult(rec);
        }
    }

    public Task<CatchUpCardState?> EditCatchUpCardAsync(string threadId, string text, long expectedVersion, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            var card = new CatchUpCardState
            {
                ThreadId = threadId,
                Text = text,
                UpdatedAt = _clock.UtcNowMs(),
                UpdatedBy = CallerMemberId,
                Version = expectedVersion + 1,
            };
            CatchUpsByThread[threadId] = card;
            return Task.FromResult<CatchUpCardState?>(card);
        }
    }

    public Task<ThreadRecord> BranchThreadAsync(string fromThreadId, long fromSeq, string title, ThreadVisibility visibility, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        var rec = new ThreadRecord
        {
            Id = $"thr_branch_{Interlocked.Increment(ref _counter)}",
            ParentThreadId = fromThreadId,
            ParentSeq = fromSeq,
            Title = title,
            Visibility = ProtoEnumName.Get(visibility),
            CreatorId = CallerMemberId,
            Status = ProtoEnumName.Get(ThreadStatus.Idle),
            CreatedAt = _clock.UtcNowMs(),
            UpdatedAt = _clock.UtcNowMs(),
        };
        lock (_gate) Threads.Insert(0, rec);
        return Task.FromResult(rec);
    }

    public Task<ThreadRecord> MarkThreadDoneAsync(string threadId, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            var idx = Threads.FindIndex(t => t.Id == threadId);
            var done = ProtoEnumName.Get(ThreadStatus.Done);
            if (idx >= 0)
            {
                Threads[idx] = Threads[idx] with { Status = done };
                return Task.FromResult(Threads[idx]);
            }

            return Task.FromResult(new ThreadRecord { Id = threadId, Status = done });
        }
    }

    public Task<ThreadRecord> MoveThreadToProjectAsync(string threadId, string projectId, bool confirm, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            var shared = ProtoEnumName.Get(ThreadVisibility.Shared);
            var idx = Threads.FindIndex(t => t.Id == threadId);
            if (idx >= 0)
            {
                Threads[idx] = Threads[idx] with { ProjectId = projectId, Visibility = shared };
                return Task.FromResult(Threads[idx]);
            }

            return Task.FromResult(new ThreadRecord { Id = threadId, ProjectId = projectId, Visibility = shared });
        }
    }

    public Task<SignOffRequestRecord> SignOffReleaseAsync(string requestId, SignOffDecision decision, string note = "", CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            var current = SignOffs.TryGetValue(requestId, out var existing)
                ? existing
                : new SignOffRequestRecord { RequestId = requestId };
            var state = decision == SignOffDecision.SignOff
                ? ProtoEnumName.Get(SignOffState.SignedOff)
                : ProtoEnumName.Get(SignOffState.Declined);
            var updated = current with
            {
                State = state,
                Signers = current.Signers.Add(new MemberRefState { MemberId = CallerMemberId, Name = CallerMemberId }),
            };
            SignOffs[requestId] = updated;
            return Task.FromResult(updated);
        }
    }

    public Task<(IReadOnlyList<MessageRecord> Messages, bool HasMore)> GetThreadHistoryAsync(string threadId, long beforeSeq, int limit = 50, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            if (!MessagesByThread.TryGetValue(threadId, out var list))
            {
                return Task.FromResult<(IReadOnlyList<MessageRecord>, bool)>((Array.Empty<MessageRecord>(), false));
            }

            var older = list.Where(m => beforeSeq <= 0 || m.Seq < beforeSeq).TakeLast(limit).ToArray();
            return Task.FromResult<(IReadOnlyList<MessageRecord>, bool)>((older, older.Length == limit));
        }
    }

    public Task<RunRecord> GetRunAsync(string runId, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            return Task.FromResult(Runs.TryGetValue(runId, out var run)
                ? run
                : new RunRecord(runId, "RUN_KIND_TURN", runId, CallerMemberId, "completed", null, null, string.Empty, string.Empty, string.Empty, null, 0));
        }
    }

    public Task<(IReadOnlyList<RunRecord> Runs, string NextPageToken)> ListRunsAsync(RunServiceListRunsRequest request, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            return Task.FromResult<(IReadOnlyList<RunRecord>, string)>((Runs.Values.ToArray(), string.Empty));
        }
    }

    public Task<IReadOnlyList<RunStepRecord>> GetRunStepsAsync(string runId, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            return Task.FromResult<IReadOnlyList<RunStepRecord>>(RunSteps.TryGetValue(runId, out var list) ? list.ToArray() : Array.Empty<RunStepRecord>());
        }
    }

    public Task<IReadOnlyList<SideEffectRecord>> ListSideEffectsAsync(string runId = "", string threadId = "", CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            IEnumerable<SideEffectRecord> seq = SideEffects.Values;
            if (!string.IsNullOrEmpty(threadId)) seq = seq.Where(s => s.ThreadId == threadId);
            if (!string.IsNullOrEmpty(runId)) seq = seq.Where(s => s.OriginId == runId || string.IsNullOrEmpty(s.OriginId));
            return Task.FromResult<IReadOnlyList<SideEffectRecord>>(seq.ToArray());
        }
    }

    public Task<(IReadOnlyList<BuildJobRecord> Jobs, QueueStatusState? Status)> ListQueueAsync(string projectId = "", bool includeRecent = true, bool mineOnly = false, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            IEnumerable<BuildJobRecord> seq = QueueJobs;
            if (!string.IsNullOrEmpty(projectId)) seq = seq.Where(j => j.ProjectId == projectId);
            if (!includeRecent) seq = seq.Where(j => BuildJobPresentation.IsActiveState(j.State));
            if (mineOnly) seq = seq.Where(j => j.InitiatorId == CallerMemberId);
            return Task.FromResult<(IReadOnlyList<BuildJobRecord>, QueueStatusState?)>((seq.ToArray(), QueueStatus));
        }
    }

    public Task<BuildJobRecord> GetJobAsync(string jobId, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            return Task.FromResult(QueueJobs.FirstOrDefault(j => j.Id == jobId) ?? new BuildJobRecord { Id = jobId });
        }
    }

    public Task<JobLogChunkRecord> GetJobLogAsync(string jobId, long offset, long length, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            if (!JobLogs.TryGetValue(jobId, out var full) || full.Length == 0 || offset >= full.Length)
            {
                return Task.FromResult(new JobLogChunkRecord(Array.Empty<byte>(), offset, 0, true));
            }

            var start = (int)Math.Max(0, offset);
            var take = (int)Math.Min(length, full.Length - start);
            var slice = new byte[take];
            Buffer.BlockCopy(full, start, slice, 0, take);
            return Task.FromResult(new JobLogChunkRecord(slice, start, full.Length, start + take >= full.Length));
        }
    }

    public Task<BuildJobRecord> CancelJobAsync(string jobId, string reason = "", CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            RecordedCancelledJobs.Add(jobId);
            var cancelled = ProtoEnumName.Get(JobState.Cancelled);
            var idx = QueueJobs.FindIndex(j => j.Id == jobId);
            if (idx >= 0)
            {
                QueueJobs[idx] = QueueJobs[idx] with { State = cancelled, EndedAt = _clock.UtcNowMs(), EndReason = reason };
                return Task.FromResult(QueueJobs[idx]);
            }

            return Task.FromResult(new BuildJobRecord { Id = jobId, State = cancelled });
        }
    }

    public Task<BuildJobRecord> RetryJobAsync(string jobId, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            var src = QueueJobs.FirstOrDefault(j => j.Id == jobId);
            var retried = new BuildJobRecord
            {
                Id = $"job_retry_{Interlocked.Increment(ref _counter)}",
                Kind = src?.Kind ?? ProtoEnumName.Get(JobKind.Test),
                ProjectId = src?.ProjectId ?? string.Empty,
                ThreadId = src?.ThreadId ?? string.Empty,
                InitiatorId = CallerMemberId,
                State = ProtoEnumName.Get(JobState.Queued),
                RetryOf = jobId,
                EnqueuedAt = _clock.UtcNowMs(),
                Position = QueueJobs.Count(j => BuildJobPresentation.IsQueuedOrHeldState(j.State)) + 1,
                Title = src?.Title ?? $"Retry {jobId}",
            };
            QueueJobs.Add(retried);
            return Task.FromResult(retried);
        }
    }

    public Task<BuildJobRecord> SetJobPriorityAsync(string jobId, JobPriority priority, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            var idx = QueueJobs.FindIndex(j => j.Id == jobId);
            if (idx >= 0)
            {
                QueueJobs[idx] = QueueJobs[idx] with { Priority = ProtoEnumName.Get(priority) };
                return Task.FromResult(QueueJobs[idx]);
            }

            return Task.FromResult(new BuildJobRecord { Id = jobId, Priority = ProtoEnumName.Get(priority) });
        }
    }

    public Task<QueueStatusState?> PauseQueueAsync(string reason = "", CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            QueueStatus = QueueStatus with { Paused = true, PausedBy = CallerMemberId, PausedAt = _clock.UtcNowMs() };
            return Task.FromResult<QueueStatusState?>(QueueStatus);
        }
    }

    public Task<QueueStatusState?> ResumeQueueAsync(CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            QueueStatus = QueueStatus with { Paused = false, PausedBy = string.Empty, PausedAt = null };
            return Task.FromResult<QueueStatusState?>(QueueStatus);
        }
    }

    public Task<IReadOnlyList<WorkspaceBranchLock>> ListLocksAsync(CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            return Task.FromResult<IReadOnlyList<WorkspaceBranchLock>>(BranchLocks.ToArray());
        }
    }

    public Task<TakeoverLease> AcquireTerminalTakeoverAsync(
        string resource,
        string threadId,
        string developerId,
        string developerName,
        CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            var now = _clock.UtcNowMs();
            var heldByOther = BranchLocks.FirstOrDefault(l =>
                string.Equals(l.Resource, resource, StringComparison.Ordinal)
                && !l.Expired
                && (l.LeaseExpiresAt == 0 || now < l.LeaseExpiresAt)
                && !string.Equals(l.HolderMemberId, developerId, StringComparison.Ordinal));
            if (heldByOther is not null)
            {
                throw new GuildRpcException(
                    ConnectCode.FailedPrecondition,
                    $"Held by {heldByOther.HolderTurnId}",
                    new ErrorDetail { Reason = GuildErrorReason.LockHeld },
                    412);
            }

            var fence = Interlocked.Increment(ref _fencingCounter);
            var lease = new TakeoverLease(
                Resource: resource,
                ThreadId: threadId,
                DeveloperId: developerId,
                DeveloperName: developerName,
                FencingToken: fence,
                BootId: "boot_fake_win",
                AcquiredAtMs: now,
                LeaseExpiresAtMs: now + 60_000,
                LeaseSeconds: 60,
                HeartbeatSeconds: 15);
            BranchLocks.RemoveAll(l => string.Equals(l.Resource, resource, StringComparison.Ordinal));
            BranchLocks.Add(new WorkspaceBranchLock(resource, $"takeover:{developerId}", developerId, developerName, fence, lease.LeaseExpiresAtMs, false, lease.BootId));
            return Task.FromResult(lease);
        }
    }

    public Task<TakeoverLease> HeartbeatTerminalTakeoverAsync(TakeoverLease lease, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            var existing = BranchLocks.FirstOrDefault(l => l.Resource == lease.Resource && l.FencingToken == lease.FencingToken && !l.Expired);
            if (existing is null)
            {
                throw new GuildRpcException(
                    ConnectCode.FailedPrecondition,
                    "Lock lost",
                    new ErrorDetail { Reason = GuildErrorReason.LockHeld },
                    412);
            }

            var renewed = lease with { LeaseExpiresAtMs = _clock.UtcNowMs() + (lease.LeaseSeconds * 1000L) };
            var idx = BranchLocks.FindIndex(l => l.Resource == lease.Resource);
            if (idx >= 0) BranchLocks[idx] = existing with { LeaseExpiresAt = renewed.LeaseExpiresAtMs };
            return Task.FromResult(renewed);
        }
    }

    public Task<TakeoverCommandResult> ExecuteTakeoverCommandAsync(
        TakeoverLease lease,
        string command,
        string projectId,
        string threadId,
        string cwdRel,
        CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            var active = BranchLocks.FirstOrDefault(l => l.Resource == lease.Resource && !l.Expired);
            if (active is null || active.FencingToken != lease.FencingToken || active.HolderMemberId != lease.DeveloperId)
            {
                throw new GuildRpcException(
                    ConnectCode.FailedPrecondition,
                    active is not null ? $"Held by {active.HolderTurnId}" : "Lock expired",
                    new ErrorDetail { Reason = GuildErrorReason.LockHeld },
                    412);
            }

            var output = $"[fence #{lease.FencingToken}] executed `{command}` as {lease.DeveloperName}";
            var entry = new TakeoverAuditEntry(
                Id: $"aud_takeover_{Interlocked.Increment(ref _counter)}",
                Resource: lease.Resource,
                ActorMemberId: lease.DeveloperId,
                ActorName: lease.DeveloperName,
                Command: command,
                FencingToken: lease.FencingToken,
                ExitCode: 0,
                OutputPreview: output,
                TimestampMs: _clock.UtcNowMs());
            if (!TakeoverAudit.TryGetValue(lease.Resource, out var list))
            {
                list = new List<TakeoverAuditEntry>();
                TakeoverAudit[lease.Resource] = list;
            }

            list.Insert(0, entry);
            return Task.FromResult(new TakeoverCommandResult(command, output, 0, entry));
        }
    }

    public Task ReleaseTerminalTakeoverAsync(TakeoverLease lease, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            BranchLocks.RemoveAll(l => l.Resource == lease.Resource && l.FencingToken == lease.FencingToken);
            return Task.CompletedTask;
        }
    }

    public Task<IReadOnlyList<TakeoverAuditEntry>> ListTakeoverAuditEntriesAsync(string resource, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            return Task.FromResult<IReadOnlyList<TakeoverAuditEntry>>(
                TakeoverAudit.TryGetValue(resource, out var list) ? list.ToArray() : Array.Empty<TakeoverAuditEntry>());
        }
    }

    public Task<IReadOnlyList<BacklogItemRecord>> ListBacklogItemsAsync(string projectId, string query = "", string column = "", CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            IEnumerable<BacklogItemRecord> seq = BacklogItems.Where(b => string.IsNullOrEmpty(projectId) || b.ProjectId == projectId);
            if (!string.IsNullOrEmpty(column)) seq = seq.Where(b => (b.Card?.Column ?? "todo") == column);
            if (!string.IsNullOrWhiteSpace(query)) seq = seq.Where(b => b.Title.Contains(query, StringComparison.OrdinalIgnoreCase));
            return Task.FromResult<IReadOnlyList<BacklogItemRecord>>(seq.ToArray());
        }
    }

    public Task<BacklogItemRecord> GetBacklogItemAsync(string itemId, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            return Task.FromResult(BacklogItems.FirstOrDefault(b => b.Id == itemId) ?? new BacklogItemRecord { Id = itemId });
        }
    }

    public Task<BacklogItemRecord> CreateBacklogItemAsync(string projectId, string title, string fieldsJson, string column, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            var n = Interlocked.Increment(ref _counter);
            var id = $"bkl_fake_{n}";
            var item = new BacklogItemRecord
            {
                Id = id,
                ProjectId = projectId,
                Key = $"GH-{n}",
                Title = title,
                FieldsJson = string.IsNullOrEmpty(fieldsJson) ? "{}" : fieldsJson,
                Version = 1,
                SyncState = ProtoEnumName.Get(SyncState.Pending),
                UpdatedBy = CallerMemberId,
                UpdatedAt = _clock.UtcNowMs(),
                Card = new BoardCardState
                {
                    BacklogItemId = id,
                    Column = string.IsNullOrEmpty(column) ? "todo" : column,
                    SortKey = $"m{n:D4}",
                    Version = 1,
                },
            };
            BacklogItems.Add(item);
            return Task.FromResult(item);
        }
    }

    public Task<BacklogItemRecord> UpdateBacklogItemAsync(string itemId, long expectedVersion, string patchJson, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            var idx = BacklogItems.FindIndex(b => b.Id == itemId);
            if (idx < 0)
            {
                throw new GuildRpcException(ConnectCode.NotFound, $"Backlog item {itemId} not found");
            }

            var current = BacklogItems[idx];
            if (expectedVersion != current.Version)
            {
                throw BuildVersionConflictException(current);
            }

            var merged = MergeFieldsJson(current.FieldsJson, patchJson, out var nextTitle);
            var updated = current with
            {
                Title = !string.IsNullOrEmpty(nextTitle) ? nextTitle : current.Title,
                FieldsJson = merged,
                Version = current.Version + 1,
                UpdatedBy = CallerMemberId,
                UpdatedAt = _clock.UtcNowMs(),
                SyncState = current.Conflicts.IsEmpty ? ProtoEnumName.Get(SyncState.Synced) : current.SyncState,
            };
            BacklogItems[idx] = updated;
            return Task.FromResult(updated);
        }
    }

    public Task<BoardCardState> MoveBoardCardAsync(string itemId, string column, string beforeId, long expectedVersion, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            RecordedCardMoves.Add((itemId, column, expectedVersion));
            var idx = BacklogItems.FindIndex(b => b.Id == itemId);
            if (idx < 0)
            {
                throw new GuildRpcException(ConnectCode.NotFound, $"Backlog item {itemId} not found");
            }

            var current = BacklogItems[idx];
            var curVer = current.Card?.Version ?? current.Version;
            if (expectedVersion != curVer)
            {
                throw BuildVersionConflictException(current);
            }

            var nextCard = new BoardCardState
            {
                BacklogItemId = itemId,
                Column = column,
                SortKey = string.IsNullOrEmpty(beforeId) ? (current.Card?.SortKey ?? "m001") : $"a_{beforeId}",
                Version = curVer + 1,
            };
            BacklogItems[idx] = current with { Card = nextCard, UpdatedAt = _clock.UtcNowMs() };
            return Task.FromResult(nextCard);
        }
    }

    public Task<BacklogItemRecord> ResolveSyncConflictAsync(string itemId, string field, SyncChoice choice, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            RecordedConflictResolutions.Add((itemId, field, choice));
            var idx = BacklogItems.FindIndex(b => b.Id == itemId);
            if (idx < 0)
            {
                throw new GuildRpcException(ConnectCode.NotFound, $"Backlog item {itemId} not found");
            }

            var current = BacklogItems[idx];
            var conflict = current.Conflicts.FirstOrDefault(c => string.Equals(c.Field, field, StringComparison.Ordinal));
            var remaining = current.Conflicts.Where(c => !string.Equals(c.Field, field, StringComparison.Ordinal)).ToImmutableArray();
            var nextTitle = current.Title;
            var nextFields = current.FieldsJson;
            if (conflict is not null)
            {
                var chosenRaw = choice == SyncChoice.Remote ? conflict.RemoteJson : conflict.LocalJson;
                var unquoted = chosenRaw.Trim().Trim('"');
                if (string.Equals(field, "title", StringComparison.OrdinalIgnoreCase))
                {
                    nextTitle = unquoted;
                }
                else
                {
                    var patch = JsonSerializer.Serialize(new Dictionary<string, string> { [field] = unquoted });
                    nextFields = MergeFieldsJson(current.FieldsJson, patch, out _);
                }
            }

            var updated = current with
            {
                Title = nextTitle,
                FieldsJson = nextFields,
                Version = current.Version + 1,
                Conflicts = remaining,
                SyncState = remaining.IsEmpty ? ProtoEnumName.Get(SyncState.Synced) : ProtoEnumName.Get(SyncState.Conflict),
                UpdatedAt = _clock.UtcNowMs(),
            };
            BacklogItems[idx] = updated;
            return Task.FromResult(updated);
        }
    }

    public Task<IReadOnlyList<SearchHitRecord>> SearchAsync(string query, IReadOnlyList<string> scopes, string projectId = "", int limit = 40, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            IEnumerable<SearchHitRecord> seq = SearchHits;
            if (!string.IsNullOrEmpty(projectId)) seq = seq.Where(h => h.ProjectId == projectId);
            if (scopes.Count > 0) seq = seq.Where(h => scopes.Contains(h.Kind, StringComparer.OrdinalIgnoreCase));
            if (!string.IsNullOrWhiteSpace(query))
            {
                seq = seq.Where(h => h.Title.Contains(query, StringComparison.OrdinalIgnoreCase) || h.Snippet.Contains(query, StringComparison.OrdinalIgnoreCase));
            }

            return Task.FromResult<IReadOnlyList<SearchHitRecord>>(seq.Take(limit).ToArray());
        }
    }

    public Task<IReadOnlyList<PaletteCommandRecord>> ListCommandsAsync(CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate) return Task.FromResult<IReadOnlyList<PaletteCommandRecord>>(Commands.ToArray());
    }

    public Task<(IReadOnlyList<NotificationRecord> Notifications, int Unread, IReadOnlyList<NotificationPreferenceRecord> Preferences)> ListNotificationsAsync(CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            var unreadEnum = ProtoEnumName.Get(NotificationState.Unread);
            var unread = Notifications.Count(n => n.State == unreadEnum);
            return Task.FromResult<(IReadOnlyList<NotificationRecord>, int, IReadOnlyList<NotificationPreferenceRecord>)>(
                (Notifications.ToArray(), unread, Preferences.ToArray()));
        }
    }

    public Task<int> MarkNotificationsReadAsync(IReadOnlyList<string> ids, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            var readEnum = ProtoEnumName.Get(NotificationState.Read);
            var unreadEnum = ProtoEnumName.Get(NotificationState.Unread);
            var set = new HashSet<string>(ids, StringComparer.Ordinal);
            for (var i = 0; i < Notifications.Count; i++)
            {
                if (set.Contains(Notifications[i].Id))
                {
                    Notifications[i] = Notifications[i] with { State = readEnum };
                }
            }

            return Task.FromResult(Notifications.Count(n => n.State == unreadEnum));
        }
    }

    public Task MarkAllNotificationsReadAsync(CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            var readEnum = ProtoEnumName.Get(NotificationState.Read);
            for (var i = 0; i < Notifications.Count; i++)
            {
                Notifications[i] = Notifications[i] with { State = readEnum };
            }

            return Task.CompletedTask;
        }
    }

    public Task<IReadOnlyList<NotificationPreferenceRecord>> UpdateNotificationPreferencesAsync(
        IReadOnlyList<NotificationPreferenceRecord> preferences,
        CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            Preferences.Clear();
            Preferences.AddRange(preferences);
            return Task.FromResult<IReadOnlyList<NotificationPreferenceRecord>>(Preferences.ToArray());
        }
    }

    public Task<long?> UpdateFocusUntilAsync(long focusUntilMs, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            FocusUntilMs = focusUntilMs > 0 ? focusUntilMs : null;
            return Task.FromResult(FocusUntilMs);
        }
    }

    public Task<OwnershipTransferRecord?> AcceptOwnershipTransferAsync(string transferId, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            if (PendingTransfer is not null && PendingTransfer.Id == transferId)
            {
                PendingTransfer = PendingTransfer with
                {
                    State = ProtoEnumName.Get(OwnershipTransferState.Accepted),
                    ResolvedAt = _clock.UtcNowMs(),
                };
            }

            return Task.FromResult(PendingTransfer);
        }
    }

    public Task<IReadOnlyList<TwoPersonRequestRecord>> ListTwoPersonActionsAsync(CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate) return Task.FromResult<IReadOnlyList<TwoPersonRequestRecord>>(TwoPersonRequests.ToArray());
    }

    public Task<TwoPersonRequestRecord> ConfirmTwoPersonActionAsync(string requestId, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            var idx = TwoPersonRequests.FindIndex(r => r.Id == requestId);
            if (idx < 0)
            {
                throw new GuildRpcException(ConnectCode.NotFound, "Two-person action not found");
            }

            var req = TwoPersonRequests[idx];
            if (req.Initiator?.MemberId == CallerMemberId)
            {
                throw new GuildRpcException(
                    ConnectCode.PermissionDenied,
                    "Initiator cannot self-confirm a two-person action (R30).",
                    new ErrorDetail { Reason = GuildErrorReason.SelfConfirm },
                    403);
            }

            var confirmed = req with
            {
                State = ProtoEnumName.Get(TwoPersonState.Confirmed),
                Second = new MemberRefState { MemberId = CallerMemberId, Name = CallerMemberId },
                SecondAt = _clock.UtcNowMs(),
            };
            TwoPersonRequests[idx] = confirmed;
            return Task.FromResult(confirmed);
        }
    }

    public Task<TwoPersonRequestRecord> CancelTwoPersonActionAsync(string requestId, string reason = "", CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            var idx = TwoPersonRequests.FindIndex(r => r.Id == requestId);
            if (idx < 0)
            {
                throw new GuildRpcException(ConnectCode.NotFound, "Two-person action not found");
            }

            var cancelled = TwoPersonRequests[idx] with { State = ProtoEnumName.Get(TwoPersonState.Cancelled), Result = reason };
            TwoPersonRequests[idx] = cancelled;
            return Task.FromResult(cancelled);
        }
    }

    public Task<HandoverRecord?> GetHandoverAsync(string memberId, CancellationToken ct = default)
    {
        ThrowIfConfigured();
        lock (_gate)
        {
            Handovers.TryGetValue(memberId, out var h);
            return Task.FromResult(h);
        }
    }

    private static GuildRpcException BuildVersionConflictException(BacklogItemRecord serverItem)
    {
        var proto = new ProtoBacklogItem
        {
            Id = serverItem.Id,
            ProjectId = serverItem.ProjectId,
            Key = serverItem.Key,
            Title = serverItem.Title,
            FieldsJson = serverItem.FieldsJson,
            Version = serverItem.Version,
            FeishuRecordId = serverItem.FeishuRecordId,
            UpdatedBy = serverItem.UpdatedBy,
            UpdatedAt = serverItem.UpdatedAt,
        };
        if (serverItem.Card is not null)
        {
            proto.Card = new ProtoBoardCard
            {
                BacklogItemId = serverItem.Card.BacklogItemId,
                Column = serverItem.Card.Column,
                SortKey = serverItem.Card.SortKey,
                Version = serverItem.Card.Version,
            };
        }

        return new GuildRpcException(
            ConnectCode.Aborted,
            $"Version conflict on {serverItem.Id}: server is at v{serverItem.Version}",
            new ErrorDetail
            {
                Reason = GuildErrorReason.VersionConflict,
                CurrentEntityType = "guildhall.v1.BacklogItem",
                CurrentEntity = ByteString.CopyFrom(proto.ToByteArray()),
            },
            409);
    }

    private static string MergeFieldsJson(string baseJson, string patchJson, out string? updatedTitle)
    {
        updatedTitle = null;
        var map = new Dictionary<string, object?>(StringComparer.Ordinal);
        TryMerge(map, baseJson);
        TryMerge(map, patchJson);
        if (map.TryGetValue("title", out var t) && t is string s && !string.IsNullOrWhiteSpace(s))
        {
            updatedTitle = s;
        }

        return JsonSerializer.Serialize(map);

        static void TryMerge(Dictionary<string, object?> dest, string json)
        {
            if (string.IsNullOrWhiteSpace(json)) return;
            try
            {
                using var doc = JsonDocument.Parse(json);
                if (doc.RootElement.ValueKind != JsonValueKind.Object) return;
                foreach (var prop in doc.RootElement.EnumerateObject())
                {
                    dest[prop.Name] = prop.Value.ValueKind switch
                    {
                        JsonValueKind.String => prop.Value.GetString(),
                        JsonValueKind.Number => prop.Value.GetRawText(),
                        JsonValueKind.True => true,
                        JsonValueKind.False => false,
                        JsonValueKind.Null => null,
                        _ => prop.Value.GetRawText(),
                    };
                }
            }
            catch (JsonException)
            {
                // Ignore malformed test fixture JSON.
            }
        }
    }
}
