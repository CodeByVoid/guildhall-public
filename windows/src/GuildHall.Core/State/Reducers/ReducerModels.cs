// Canonical immutable projection models and proto converters matching
// backend/internal/stream/reducers/types.go and contracts/conformance/schema.json byte-for-byte.

using System.Collections.Immutable;
using System.Text.Json.Serialization;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;
using ProtoThread = GuildHall.Core.Gen.V1.Thread;

namespace GuildHall.Core.State.Reducers;

public sealed record MemberRefState
{
    [JsonPropertyName("member_id")] public string MemberId { get; init; } = string.Empty;
    [JsonPropertyName("name")] public string Name { get; init; } = string.Empty;
}

public sealed record BlobRefState
{
    [JsonPropertyName("sha256")] public string Sha256 { get; init; } = string.Empty;
    [JsonPropertyName("size_bytes")] public long SizeBytes { get; init; }
    [JsonPropertyName("content_type")] public string ContentType { get; init; } = string.Empty;
    [JsonPropertyName("name")] public string Name { get; init; } = string.Empty;
}

public sealed record AttachmentState
{
    [JsonPropertyName("blob")] public BlobRefState? Blob { get; init; }
    [JsonPropertyName("preview_sha256")] public string PreviewSha256 { get; init; } = string.Empty;
}

public sealed record ReactionState
{
    [JsonPropertyName("emoji")] public string Emoji { get; init; } = string.Empty;
    [JsonPropertyName("member_ids")] public ImmutableArray<string> MemberIds { get; init; } = ImmutableArray<string>.Empty;
}

public sealed record MessageRecord
{
    [JsonPropertyName("id")] public string Id { get; init; } = string.Empty;
    [JsonPropertyName("thread_id")] public string ThreadId { get; init; } = string.Empty;
    [JsonPropertyName("seq")] public long Seq { get; init; }
    [JsonPropertyName("sender_id")] public string SenderId { get; init; } = string.Empty;
    [JsonPropertyName("client_msg_id")] public string ClientMsgId { get; init; } = string.Empty;
    [JsonPropertyName("kind")] public string Kind { get; init; } = string.Empty;
    [JsonPropertyName("mode")] public string Mode { get; init; } = string.Empty;
    [JsonPropertyName("state")] public string State { get; init; } = string.Empty;
    [JsonPropertyName("text")] public string Text { get; init; } = string.Empty;
    [JsonPropertyName("attachments")] public ImmutableArray<AttachmentState> Attachments { get; init; } = ImmutableArray<AttachmentState>.Empty;
    [JsonPropertyName("turn_id")] public string TurnId { get; init; } = string.Empty;
    [JsonPropertyName("created_at")] public long CreatedAt { get; init; }
    [JsonPropertyName("reactions")] public ImmutableArray<ReactionState> Reactions { get; init; } = ImmutableArray<ReactionState>.Empty;
    [JsonPropertyName("reply_to_id")] public string ReplyToId { get; init; } = string.Empty;
}

public sealed record ThreadRecord
{
    [JsonPropertyName("id")] public string Id { get; init; } = string.Empty;
    [JsonPropertyName("project_id")] public string ProjectId { get; init; } = string.Empty;
    [JsonPropertyName("visibility")] public string Visibility { get; init; } = string.Empty;
    [JsonPropertyName("creator_id")] public string CreatorId { get; init; } = string.Empty;
    [JsonPropertyName("title")] public string Title { get; init; } = string.Empty;
    [JsonPropertyName("status")] public string Status { get; init; } = string.Empty;
    [JsonPropertyName("backend_override")] public string BackendOverride { get; init; } = string.Empty;
    [JsonPropertyName("repository_id")] public string RepositoryId { get; init; } = string.Empty;
    [JsonPropertyName("branch")] public string Branch { get; init; } = string.Empty;
    [JsonPropertyName("parent_thread_id")] public string ParentThreadId { get; init; } = string.Empty;
    [JsonPropertyName("parent_seq")] public long ParentSeq { get; init; }
    [JsonPropertyName("budget_cap_micro")] public long? BudgetCapMicro { get; init; }
    [JsonPropertyName("last_seq")] public long LastSeq { get; init; }
    [JsonPropertyName("created_at")] public long CreatedAt { get; init; }
    [JsonPropertyName("updated_at")] public long UpdatedAt { get; init; }
    [JsonPropertyName("queued_messages")] public int QueuedMessages { get; init; }
    [JsonPropertyName("waiting_reason")] public string WaitingReason { get; init; } = string.Empty;
    [JsonPropertyName("unread")] public long Unread { get; init; }
}

public sealed record TurnRecord
{
    [JsonPropertyName("id")] public string Id { get; init; } = string.Empty;
    [JsonPropertyName("thread_id")] public string ThreadId { get; init; } = string.Empty;
    [JsonPropertyName("initiator_id")] public string InitiatorId { get; init; } = string.Empty;
    [JsonPropertyName("cosender_ids")] public ImmutableArray<string> CosenderIds { get; init; } = ImmutableArray<string>.Empty;
    [JsonPropertyName("state")] public string State { get; init; } = string.Empty;
    [JsonPropertyName("backend")] public string Backend { get; init; } = string.Empty;
    [JsonPropertyName("profile")] public string Profile { get; init; } = string.Empty;
    [JsonPropertyName("model")] public string Model { get; init; } = string.Empty;
    [JsonPropertyName("effort")] public string Effort { get; init; } = string.Empty;
    [JsonPropertyName("started_at")] public long? StartedAt { get; init; }
    [JsonPropertyName("ended_at")] public long? EndedAt { get; init; }
    [JsonPropertyName("tokens_in")] public long TokensIn { get; init; }
    [JsonPropertyName("tokens_out")] public long TokensOut { get; init; }
    [JsonPropertyName("cost_micro")] public long CostMicro { get; init; }
    [JsonPropertyName("end_reason")] public string EndReason { get; init; } = string.Empty;
    [JsonPropertyName("merged_message_seqs")] public ImmutableArray<long> MergedMessageSeqs { get; init; } = ImmutableArray<long>.Empty;
}

public sealed record TurnWaitingDetailState
{
    [JsonPropertyName("window_end_at")] public long? WindowEndAt { get; init; }
    [JsonPropertyName("window_start_at")] public long? WindowStartAt { get; init; }
    [JsonPropertyName("eta_at")] public long? EtaAt { get; init; }
    [JsonPropertyName("expected_duration_s")] public long? ExpectedDurationS { get; init; }
    [JsonPropertyName("n_ahead")] public int? NAhead { get; init; }
    [JsonPropertyName("started_by_name")] public string StartedByName { get; init; } = string.Empty;
    [JsonPropertyName("action_key")] public string ActionKey { get; init; } = string.Empty;
    [JsonPropertyName("lock_resource")] public string LockResource { get; init; } = string.Empty;
    [JsonPropertyName("job_id")] public string JobId { get; init; } = string.Empty;
}

public sealed record TurnWaitingState
{
    [JsonPropertyName("turn_id")] public string TurnId { get; init; } = string.Empty;
    [JsonPropertyName("reason")] public string Reason { get; init; } = string.Empty;
    [JsonPropertyName("detail")] public TurnWaitingDetailState? Detail { get; init; }
}

public sealed record StreamingTextState
{
    [JsonPropertyName("turn_id")] public string TurnId { get; init; } = string.Empty;
    [JsonPropertyName("item_id")] public string ItemId { get; init; } = string.Empty;
    [JsonPropertyName("kind")] public string Kind { get; init; } = string.Empty;
    [JsonPropertyName("text")] public string Text { get; init; } = string.Empty;
}

public sealed record PlanStepState
{
    [JsonPropertyName("title")] public string Title { get; init; } = string.Empty;
    [JsonPropertyName("state")] public string State { get; init; } = string.Empty;
}

public sealed record AgentToolState
{
    [JsonPropertyName("turn_id")] public string TurnId { get; init; } = string.Empty;
    [JsonPropertyName("call_id")] public string CallId { get; init; } = string.Empty;
    [JsonPropertyName("tool")] public string Tool { get; init; } = string.Empty;
    [JsonPropertyName("title")] public string Title { get; init; } = string.Empty;
    [JsonPropertyName("input_summary")] public string InputSummary { get; init; } = string.Empty;
    [JsonPropertyName("output_summary")] public string OutputSummary { get; init; } = string.Empty;
    [JsonPropertyName("state")] public string State { get; init; } = string.Empty;
    [JsonPropertyName("exit_code")] public int? ExitCode { get; init; }
    [JsonPropertyName("terminal_output_base64")] public string TerminalOutputBase64 { get; init; } = string.Empty;
}

public sealed record AgentFileChangeState
{
    [JsonPropertyName("turn_id")] public string TurnId { get; init; } = string.Empty;
    [JsonPropertyName("path")] public string Path { get; init; } = string.Empty;
    [JsonPropertyName("change")] public string Change { get; init; } = string.Empty;
    [JsonPropertyName("additions")] public int Additions { get; init; }
    [JsonPropertyName("deletions")] public int Deletions { get; init; }
}

public sealed record AgentQuestionState
{
    [JsonPropertyName("turn_id")] public string TurnId { get; init; } = string.Empty;
    [JsonPropertyName("question")] public string Question { get; init; } = string.Empty;
    [JsonPropertyName("options")] public ImmutableArray<string> Options { get; init; } = ImmutableArray<string>.Empty;
}

public sealed record ApprovalState
{
    [JsonPropertyName("approval_id")] public string ApprovalId { get; init; } = string.Empty;
    [JsonPropertyName("category")] public string Category { get; init; } = string.Empty;
    [JsonPropertyName("state")] public string State { get; init; } = string.Empty;
    [JsonPropertyName("feishu_instance")] public string FeishuInstance { get; init; } = string.Empty;
    [JsonPropertyName("deadline")] public long? Deadline { get; init; }
    [JsonPropertyName("summary")] public string Summary { get; init; } = string.Empty;
}

public sealed record LockState
{
    [JsonPropertyName("resource")] public string Resource { get; init; } = string.Empty;
    [JsonPropertyName("state")] public string State { get; init; } = string.Empty;
    [JsonPropertyName("holder_turn_id")] public string HolderTurnId { get; init; } = string.Empty;
    [JsonPropertyName("fencing_token")] public long FencingToken { get; init; }
    [JsonPropertyName("waiting_turn_id")] public string WaitingTurnId { get; init; } = string.Empty;
}

public sealed record SideEffectRecord
{
    [JsonPropertyName("id")] public string Id { get; init; } = string.Empty;
    [JsonPropertyName("origin_kind")] public string OriginKind { get; init; } = string.Empty;
    [JsonPropertyName("origin_id")] public string OriginId { get; init; } = string.Empty;
    [JsonPropertyName("thread_id")] public string ThreadId { get; init; } = string.Empty;
    [JsonPropertyName("initiator_id")] public string InitiatorId { get; init; } = string.Empty;
    [JsonPropertyName("kind")] public string Kind { get; init; } = string.Empty;
    [JsonPropertyName("target")] public string Target { get; init; } = string.Empty;
    [JsonPropertyName("state")] public string State { get; init; } = string.Empty;
    [JsonPropertyName("attempts")] public int Attempts { get; init; }
    [JsonPropertyName("result")] public string Result { get; init; } = string.Empty;
    [JsonPropertyName("created_at")] public long CreatedAt { get; init; }
    [JsonPropertyName("updated_at")] public long UpdatedAt { get; init; }
    [JsonPropertyName("resolved_by")] public string ResolvedBy { get; init; } = string.Empty;
    [JsonPropertyName("resolution")] public string Resolution { get; init; } = string.Empty;
}

public sealed record CatchUpCardState
{
    [JsonPropertyName("thread_id")] public string ThreadId { get; init; } = string.Empty;
    [JsonPropertyName("text")] public string Text { get; init; } = string.Empty;
    [JsonPropertyName("updated_at")] public long UpdatedAt { get; init; }
    [JsonPropertyName("updated_by")] public string UpdatedBy { get; init; } = string.Empty;
    [JsonPropertyName("version")] public long Version { get; init; }
    [JsonPropertyName("covers_up_to_seq")] public long CoversUpToSeq { get; init; }
}

public sealed record DecisionRecord
{
    [JsonPropertyName("id")] public string Id { get; init; } = string.Empty;
    [JsonPropertyName("thread_id")] public string ThreadId { get; init; } = string.Empty;
    [JsonPropertyName("message_id")] public string MessageId { get; init; } = string.Empty;
    [JsonPropertyName("what")] public string What { get; init; } = string.Empty;
    [JsonPropertyName("why")] public string Why { get; init; } = string.Empty;
    [JsonPropertyName("who")] public string Who { get; init; } = string.Empty;
    [JsonPropertyName("at")] public long At { get; init; }
}

public sealed record InterruptedState
{
    [JsonPropertyName("confirmed")] public ImmutableArray<string> Confirmed { get; init; } = ImmutableArray<string>.Empty;
    [JsonPropertyName("uncertain")] public ImmutableArray<string> Uncertain { get; init; } = ImmutableArray<string>.Empty;
}

public sealed record MemberPresenceState
{
    [JsonPropertyName("member_id")] public string MemberId { get; init; } = string.Empty;
    [JsonPropertyName("state")] public string State { get; init; } = string.Empty;
}

public sealed record RouteState
{
    [JsonPropertyName("kind")] public string Kind { get; init; } = string.Empty;
    [JsonPropertyName("node_id")] public string NodeId { get; init; } = string.Empty;
    [JsonPropertyName("node_name")] public string NodeName { get; init; } = string.Empty;
    [JsonPropertyName("cloud_runner_id")] public string CloudRunnerId { get; init; } = string.Empty;
    [JsonPropertyName("cloud_runner_name")] public string CloudRunnerName { get; init; } = string.Empty;
    [JsonPropertyName("label")] public string Label { get; init; } = string.Empty;
    [JsonPropertyName("reason_key")] public string ReasonKey { get; init; } = string.Empty;
}

public sealed record SignedWithState
{
    [JsonPropertyName("app_key")] public string AppKey { get; init; } = string.Empty;
    [JsonPropertyName("method")] public string Method { get; init; } = string.Empty;
    [JsonPropertyName("devinfo_commit")] public string DevinfoCommit { get; init; } = string.Empty;
    [JsonPropertyName("label")] public string Label { get; init; } = string.Empty;
}

public sealed record ManualWindowState
{
    [JsonPropertyName("by")] public string By { get; init; } = string.Empty;
    [JsonPropertyName("by_name")] public string ByName { get; init; } = string.Empty;
    [JsonPropertyName("at")] public long At { get; init; }
}

public sealed record ArtifactState
{
    [JsonPropertyName("name")] public string Name { get; init; } = string.Empty;
    [JsonPropertyName("sha256")] public string Sha256 { get; init; } = string.Empty;
    [JsonPropertyName("size_bytes")] public long SizeBytes { get; init; }
    [JsonPropertyName("retention_class")] public string RetentionClass { get; init; } = string.Empty;
}

public sealed record BuildJobRecord
{
    [JsonPropertyName("id")] public string Id { get; init; } = string.Empty;
    [JsonPropertyName("kind")] public string Kind { get; init; } = string.Empty;
    [JsonPropertyName("project_id")] public string ProjectId { get; init; } = string.Empty;
    [JsonPropertyName("thread_id")] public string ThreadId { get; init; } = string.Empty;
    [JsonPropertyName("turn_id")] public string TurnId { get; init; } = string.Empty;
    [JsonPropertyName("initiator_id")] public string InitiatorId { get; init; } = string.Empty;
    [JsonPropertyName("priority")] public string Priority { get; init; } = string.Empty;
    [JsonPropertyName("state")] public string State { get; init; } = string.Empty;
    [JsonPropertyName("enqueued_at")] public long EnqueuedAt { get; init; }
    [JsonPropertyName("started_at")] public long? StartedAt { get; init; }
    [JsonPropertyName("ended_at")] public long? EndedAt { get; init; }
    [JsonPropertyName("cmd")] public string Cmd { get; init; } = string.Empty;
    [JsonPropertyName("cwd_rel")] public string CwdRel { get; init; } = string.Empty;
    [JsonPropertyName("src_commit")] public string SrcCommit { get; init; } = string.Empty;
    [JsonPropertyName("timeout_s")] public int TimeoutS { get; init; }
    [JsonPropertyName("exit_code")] public int? ExitCode { get; init; }
    [JsonPropertyName("summary")] public string Summary { get; init; } = string.Empty;
    [JsonPropertyName("artifacts")] public ImmutableArray<ArtifactState> Artifacts { get; init; } = ImmutableArray<ArtifactState>.Empty;
    [JsonPropertyName("replaced_by")] public string ReplacedBy { get; init; } = string.Empty;
    [JsonPropertyName("resource_class")] public string ResourceClass { get; init; } = string.Empty;
    [JsonPropertyName("route")] public RouteState? Route { get; init; }
    [JsonPropertyName("node_id")] public string NodeId { get; init; } = string.Empty;
    [JsonPropertyName("node_name")] public string NodeName { get; init; } = string.Empty;
    [JsonPropertyName("ran_on")] public string RanOn { get; init; } = string.Empty;
    [JsonPropertyName("waiting_reason")] public string WaitingReason { get; init; } = string.Empty;
    [JsonPropertyName("needs_signing")] public bool NeedsSigning { get; init; }
    [JsonPropertyName("signed_with")] public SignedWithState? SignedWith { get; init; }
    [JsonPropertyName("build_number")] public long? BuildNumber { get; init; }
    [JsonPropertyName("retry_of")] public string RetryOf { get; init; } = string.Empty;
    [JsonPropertyName("end_reason")] public string EndReason { get; init; } = string.Empty;
    [JsonPropertyName("position")] public int Position { get; init; }
    [JsonPropertyName("eta_at")] public long? EtaAt { get; init; }
    [JsonPropertyName("node_required")] public bool NodeRequired { get; init; }
    [JsonPropertyName("manual_window")] public ManualWindowState? ManualWindow { get; init; }
    [JsonPropertyName("heavy_type")] public string HeavyType { get; init; } = string.Empty;
    [JsonPropertyName("requires")] public ImmutableArray<string> Requires { get; init; } = ImmutableArray<string>.Empty;
    [JsonPropertyName("title")] public string Title { get; init; } = string.Empty;
    [JsonPropertyName("app_key")] public string AppKey { get; init; } = string.Empty;
    [JsonPropertyName("channel")] public string Channel { get; init; } = string.Empty;
    [JsonPropertyName("progress_percent")] public int? ProgressPercent { get; init; }
    [JsonPropertyName("progress_label")] public string ProgressLabel { get; init; } = string.Empty;
}

public sealed record QueueStatusState
{
    [JsonPropertyName("paused")] public bool Paused { get; init; }
    [JsonPropertyName("paused_by")] public string PausedBy { get; init; } = string.Empty;
    [JsonPropertyName("paused_at")] public long? PausedAt { get; init; }
    [JsonPropertyName("length")] public int Length { get; init; }
    [JsonPropertyName("running_job_id")] public string RunningJobId { get; init; } = string.Empty;
    [JsonPropertyName("manual_window")] public ManualWindowState? ManualWindow { get; init; }
}

public sealed record SignOffRequestRecord
{
    [JsonPropertyName("request_id")] public string RequestId { get; init; } = string.Empty;
    [JsonPropertyName("job_id")] public string JobId { get; init; } = string.Empty;
    [JsonPropertyName("thread_id")] public string ThreadId { get; init; } = string.Empty;
    [JsonPropertyName("app_key")] public string AppKey { get; init; } = string.Empty;
    [JsonPropertyName("version")] public string Version { get; init; } = string.Empty;
    [JsonPropertyName("build_number")] public long BuildNumber { get; init; }
    [JsonPropertyName("kind")] public string Kind { get; init; } = string.Empty;
    [JsonPropertyName("required_signers")] public int RequiredSigners { get; init; }
    [JsonPropertyName("signers")] public ImmutableArray<MemberRefState> Signers { get; init; } = ImmutableArray<MemberRefState>.Empty;
    [JsonPropertyName("state")] public string State { get; init; } = string.Empty;
    [JsonPropertyName("expires_at")] public long ExpiresAt { get; init; }
}

public sealed record ProjectRecord
{
    [JsonPropertyName("id")] public string Id { get; init; } = string.Empty;
    [JsonPropertyName("organization_id")] public string OrganizationId { get; init; } = string.Empty;
    [JsonPropertyName("name")] public string Name { get; init; } = string.Empty;
    [JsonPropertyName("stage")] public string Stage { get; init; } = string.Empty;
    [JsonPropertyName("default_backend")] public string DefaultBackend { get; init; } = string.Empty;
    [JsonPropertyName("feishu_group_id")] public string FeishuGroupId { get; init; } = string.Empty;
    [JsonPropertyName("feishu_base_app")] public string FeishuBaseApp { get; init; } = string.Empty;
    [JsonPropertyName("repository_ids")] public ImmutableArray<string> RepositoryIds { get; init; } = ImmutableArray<string>.Empty;
    [JsonPropertyName("created_at")] public long CreatedAt { get; init; }
    [JsonPropertyName("version")] public long Version { get; init; }
    [JsonPropertyName("department_id")] public string DepartmentId { get; init; } = string.Empty;
}

public sealed record BoardCardState
{
    [JsonPropertyName("backlog_item_id")] public string BacklogItemId { get; init; } = string.Empty;
    [JsonPropertyName("column")] public string Column { get; init; } = string.Empty;
    [JsonPropertyName("sort_key")] public string SortKey { get; init; } = string.Empty;
    [JsonPropertyName("version")] public long Version { get; init; }
}

public sealed record SyncConflictState
{
    [JsonPropertyName("field")] public string Field { get; init; } = string.Empty;
    [JsonPropertyName("local_json")] public string LocalJson { get; init; } = string.Empty;
    [JsonPropertyName("remote_json")] public string RemoteJson { get; init; } = string.Empty;
    [JsonPropertyName("base_json")] public string BaseJson { get; init; } = string.Empty;
}

public sealed record BacklogItemRecord
{
    [JsonPropertyName("id")] public string Id { get; init; } = string.Empty;
    [JsonPropertyName("project_id")] public string ProjectId { get; init; } = string.Empty;
    [JsonPropertyName("key")] public string Key { get; init; } = string.Empty;
    [JsonPropertyName("title")] public string Title { get; init; } = string.Empty;
    [JsonPropertyName("fields_json")] public string FieldsJson { get; init; } = string.Empty;
    [JsonPropertyName("version")] public long Version { get; init; }
    [JsonPropertyName("feishu_record_id")] public string FeishuRecordId { get; init; } = string.Empty;
    [JsonPropertyName("sync_state")] public string SyncState { get; init; } = string.Empty;
    [JsonPropertyName("conflicts")] public ImmutableArray<SyncConflictState> Conflicts { get; init; } = ImmutableArray<SyncConflictState>.Empty;
    [JsonPropertyName("updated_by")] public string UpdatedBy { get; init; } = string.Empty;
    [JsonPropertyName("updated_at")] public long UpdatedAt { get; init; }
    [JsonPropertyName("card")] public BoardCardState? Card { get; init; }
}

public sealed record DailyLogEntryRecord
{
    [JsonPropertyName("id")] public string Id { get; init; } = string.Empty;
    [JsonPropertyName("project_id")] public string ProjectId { get; init; } = string.Empty;
    [JsonPropertyName("day")] public string Day { get; init; } = string.Empty;
    [JsonPropertyName("kind")] public string Kind { get; init; } = string.Empty;
    [JsonPropertyName("ref")] public string Ref { get; init; } = string.Empty;
    [JsonPropertyName("body")] public string Body { get; init; } = string.Empty;
    [JsonPropertyName("at")] public long At { get; init; }
}

public sealed record RoleGrantRecord
{
    [JsonPropertyName("member_id")] public string MemberId { get; init; } = string.Empty;
    [JsonPropertyName("role")] public string Role { get; init; } = string.Empty;
    [JsonPropertyName("scope")] public string Scope { get; init; } = string.Empty;
    [JsonPropertyName("granted_by")] public string GrantedBy { get; init; } = string.Empty;
    [JsonPropertyName("granted_at")] public long GrantedAt { get; init; }
    [JsonPropertyName("expires_at")] public long? ExpiresAt { get; init; }
    [JsonPropertyName("reason")] public string Reason { get; init; } = string.Empty;
    [JsonPropertyName("grant_id")] public string GrantId { get; init; } = string.Empty;

    [JsonIgnore]
    public string CanonicalKey => !string.IsNullOrEmpty(GrantId) ? GrantId : $"{MemberId}|{Role}|{Scope}";
}

public sealed record MemberRecord
{
    [JsonPropertyName("id")] public string Id { get; init; } = string.Empty;
    [JsonPropertyName("name")] public string Name { get; init; } = string.Empty;
    [JsonPropertyName("status")] public string Status { get; init; } = string.Empty;
    [JsonPropertyName("feishu_open_id")] public string FeishuOpenId { get; init; } = string.Empty;
    [JsonPropertyName("feishu_union_id")] public string FeishuUnionId { get; init; } = string.Empty;
    [JsonPropertyName("language")] public string Language { get; init; } = string.Empty;
    [JsonPropertyName("git_name")] public string GitName { get; init; } = string.Empty;
    [JsonPropertyName("git_email")] public string GitEmail { get; init; } = string.Empty;
    [JsonPropertyName("github_login")] public string GithubLogin { get; init; } = string.Empty;
    [JsonPropertyName("department_id")] public string DepartmentId { get; init; } = string.Empty;
    [JsonPropertyName("department_name")] public string DepartmentName { get; init; } = string.Empty;
    [JsonPropertyName("provisioned_by")] public string ProvisionedBy { get; init; } = string.Empty;
    [JsonPropertyName("provisioned_at")] public long? ProvisionedAt { get; init; }
    [JsonPropertyName("deactivated_at")] public long? DeactivatedAt { get; init; }
    [JsonPropertyName("deactivated_by")] public string DeactivatedBy { get; init; } = string.Empty;
    [JsonPropertyName("last_sign_in_at")] public long? LastSignInAt { get; init; }
    [JsonPropertyName("roles")] public ImmutableArray<RoleGrantRecord> Roles { get; init; } = ImmutableArray<RoleGrantRecord>.Empty;
    [JsonPropertyName("project_ids")] public ImmutableArray<string> ProjectIds { get; init; } = ImmutableArray<string>.Empty;
    [JsonPropertyName("is_owner")] public bool IsOwner { get; init; }
    [JsonPropertyName("version")] public long Version { get; init; }
    [JsonPropertyName("focus_until")] public long? FocusUntil { get; init; }
}

public sealed record NotificationRecord
{
    [JsonPropertyName("id")] public string Id { get; init; } = string.Empty;
    [JsonPropertyName("kind")] public string Kind { get; init; } = string.Empty;
    [JsonPropertyName("ref")] public string Ref { get; init; } = string.Empty;
    [JsonPropertyName("state")] public string State { get; init; } = string.Empty;
    [JsonPropertyName("held_until")] public long? HeldUntil { get; init; }
    [JsonPropertyName("at")] public long At { get; init; }
    [JsonPropertyName("title_key")] public string TitleKey { get; init; } = string.Empty;
    [JsonPropertyName("params")] public ImmutableDictionary<string, string> Params { get; init; } = ImmutableDictionary<string, string>.Empty;
    [JsonPropertyName("link")] public string Link { get; init; } = string.Empty;
}

public sealed record SettingRecord
{
    [JsonPropertyName("key")] public string Key { get; init; } = string.Empty;
    [JsonPropertyName("scope")] public string Scope { get; init; } = string.Empty;
    [JsonPropertyName("value_json")] public string ValueJson { get; init; } = string.Empty;
    [JsonPropertyName("default_json")] public string DefaultJson { get; init; } = string.Empty;
    [JsonPropertyName("is_set")] public bool IsSet { get; init; }
    [JsonPropertyName("version")] public long Version { get; init; }
    [JsonPropertyName("updated_by")] public string UpdatedBy { get; init; } = string.Empty;
    [JsonPropertyName("updated_at")] public long? UpdatedAt { get; init; }
    [JsonPropertyName("edit_role")] public string EditRole { get; init; } = string.Empty;
}

public sealed record PrivacyRecord
{
    [JsonPropertyName("current_version")] public int CurrentVersion { get; init; }
    [JsonPropertyName("acked_version")] public int AckedVersion { get; init; }
    [JsonPropertyName("needs_ack")] public bool NeedsAck { get; init; }

    public static PrivacyRecord? FromProto(PrivacyState? state)
    {
        if (state is null)
        {
            return null;
        }

        return new PrivacyRecord
        {
            CurrentVersion = state.CurrentVersion,
            AckedVersion = state.AckedVersion,
            NeedsAck = state.AckedVersion < state.CurrentVersion,
        };
    }
}

public sealed record OwnershipTransferRecord
{
    [JsonPropertyName("id")] public string Id { get; init; } = string.Empty;
    [JsonPropertyName("from")] public MemberRefState? From { get; init; }
    [JsonPropertyName("to")] public MemberRefState? To { get; init; }
    [JsonPropertyName("started_at")] public long StartedAt { get; init; }
    [JsonPropertyName("expires_at")] public long ExpiresAt { get; init; }
    [JsonPropertyName("state")] public string State { get; init; } = string.Empty;
    [JsonPropertyName("resolved_at")] public long? ResolvedAt { get; init; }
}

public sealed record AlertRoutedRecord
{
    [JsonPropertyName("alert_id")] public string AlertId { get; init; } = string.Empty;
    [JsonPropertyName("escalation_level")] public int EscalationLevel { get; init; }
}

public sealed record HubProfileState
{
    [JsonPropertyName("name")] public string Name { get; init; } = string.Empty;
    [JsonPropertyName("memory_bytes")] public long MemoryBytes { get; init; }
    [JsonPropertyName("disk_class")] public string DiskClass { get; init; } = string.Empty;
    [JsonPropertyName("forced")] public bool Forced { get; init; }
    [JsonPropertyName("restart_needed")] public bool RestartNeeded { get; init; }
    [JsonPropertyName("display_name")] public string DisplayName { get; init; } = string.Empty;
    [JsonPropertyName("display_key")] public string DisplayKey { get; init; } = string.Empty;
    [JsonPropertyName("detected")] public string Detected { get; init; } = string.Empty;
}

public sealed record DegradedReasonState
{
    [JsonPropertyName("kind")] public string Kind { get; init; } = string.Empty;
    [JsonPropertyName("since")] public long Since { get; init; }
    [JsonPropertyName("expected_until")] public long? ExpectedUntil { get; init; }
    [JsonPropertyName("expected_duration_s")] public long? ExpectedDurationS { get; init; }
    [JsonPropertyName("params")] public ImmutableDictionary<string, string> Params { get; init; } = ImmutableDictionary<string, string>.Empty;
}

public sealed record MemoryStatusState
{
    [JsonPropertyName("pressure")] public string Pressure { get; init; } = string.Empty;
    [JsonPropertyName("used_bytes")] public long UsedBytes { get; init; }
    [JsonPropertyName("total_bytes")] public long TotalBytes { get; init; }
    [JsonPropertyName("swap_bytes")] public long SwapBytes { get; init; }
    [JsonPropertyName("compressed_bytes")] public long CompressedBytes { get; init; }
    [JsonPropertyName("swap_writes_today_bytes")] public long SwapWritesTodayBytes { get; init; }
}

public sealed record DiskStatusState
{
    [JsonPropertyName("used_percent")] public int UsedPercent { get; init; }
    [JsonPropertyName("level")] public int Level { get; init; }
    [JsonPropertyName("free_bytes")] public long FreeBytes { get; init; }
}

public sealed record HubQueueStatusState
{
    [JsonPropertyName("paused")] public bool Paused { get; init; }
    [JsonPropertyName("paused_by")] public string PausedBy { get; init; } = string.Empty;
    [JsonPropertyName("paused_at")] public long? PausedAt { get; init; }
    [JsonPropertyName("length")] public int Length { get; init; }
    [JsonPropertyName("running_job_id")] public string RunningJobId { get; init; } = string.Empty;
    [JsonPropertyName("running_route")] public string RunningRoute { get; init; } = string.Empty;
}

public sealed record WindowStatusState
{
    [JsonPropertyName("enabled")] public bool Enabled { get; init; }
    [JsonPropertyName("effective")] public bool Effective { get; init; }
    [JsonPropertyName("active")] public bool Active { get; init; }
    [JsonPropertyName("manual")] public bool Manual { get; init; }
    [JsonPropertyName("manual_by")] public string ManualBy { get; init; } = string.Empty;
    [JsonPropertyName("manual_at")] public long? ManualAt { get; init; }
    [JsonPropertyName("start")] public string Start { get; init; } = string.Empty;
    [JsonPropertyName("end")] public string End { get; init; } = string.Empty;
    [JsonPropertyName("days")] public ImmutableArray<string> Days { get; init; } = ImmutableArray<string>.Empty;
    [JsonPropertyName("next_start_at")] public long? NextStartAt { get; init; }
    [JsonPropertyName("next_end_at")] public long? NextEndAt { get; init; }
    [JsonPropertyName("state")] public string State { get; init; } = string.Empty;
    [JsonPropertyName("heavy_jobs_waiting")] public int HeavyJobsWaiting { get; init; }
    [JsonPropertyName("config_version")] public long ConfigVersion { get; init; }
}

public sealed record UpsStatusState
{
    [JsonPropertyName("present")] public bool Present { get; init; }
    [JsonPropertyName("on_battery")] public bool OnBattery { get; init; }
    [JsonPropertyName("percent")] public int Percent { get; init; }
    [JsonPropertyName("minutes_left")] public int MinutesLeft { get; init; }
    [JsonPropertyName("state")] public string State { get; init; } = string.Empty;
}

public sealed record KillSwitchStatusState
{
    [JsonPropertyName("on")] public bool On { get; init; }
    [JsonPropertyName("scope")] public string Scope { get; init; } = string.Empty;
    [JsonPropertyName("include_build_intake")] public bool IncludeBuildIntake { get; init; }
}

public sealed record AlertCountsState
{
    [JsonPropertyName("open")] public int Open { get; init; }
    [JsonPropertyName("critical")] public int Critical { get; init; }
    [JsonPropertyName("warning")] public int Warning { get; init; }
    [JsonPropertyName("info")] public int Info { get; init; }
    [JsonPropertyName("unacknowledged")] public int Unacknowledged { get; init; }
}

public sealed record OnDutyPersonState
{
    [JsonPropertyName("member_id")] public string MemberId { get; init; } = string.Empty;
    [JsonPropertyName("name")] public string Name { get; init; } = string.Empty;
    [JsonPropertyName("until")] public long Until { get; init; }
}

public sealed record OnDutyNowState
{
    [JsonPropertyName("primary")] public OnDutyPersonState? Primary { get; init; }
    [JsonPropertyName("backup")] public OnDutyPersonState? Backup { get; init; }
    [JsonPropertyName("roster_configured")] public bool RosterConfigured { get; init; }
}

public sealed record HubStatusState
{
    [JsonPropertyName("sent_at")] public long SentAt { get; init; }
    [JsonPropertyName("degraded")] public ImmutableArray<DegradedReasonState> Degraded { get; init; } = ImmutableArray<DegradedReasonState>.Empty;
    [JsonPropertyName("affects_me")] public ImmutableArray<string> AffectsMe { get; init; } = ImmutableArray<string>.Empty;
    [JsonPropertyName("memory")] public MemoryStatusState? Memory { get; init; }
    [JsonPropertyName("disk")] public DiskStatusState? Disk { get; init; }
    [JsonPropertyName("queue")] public HubQueueStatusState? Queue { get; init; }
    [JsonPropertyName("profile")] public HubProfileState? Profile { get; init; }
    [JsonPropertyName("window")] public WindowStatusState? Window { get; init; }
    [JsonPropertyName("ups")] public UpsStatusState? Ups { get; init; }
    [JsonPropertyName("kill_switch")] public KillSwitchStatusState? KillSwitch { get; init; }
    [JsonPropertyName("recovering")] public bool Recovering { get; init; }
    [JsonPropertyName("alerts")] public AlertCountsState? Alerts { get; init; }
    [JsonPropertyName("on_duty")] public OnDutyNowState? OnDuty { get; init; }
}

public sealed record HeaderIndicatorState
{
    [JsonPropertyName("visible")] public bool Visible { get; init; }
    [JsonPropertyName("primary_kind")] public string PrimaryKind { get; init; } = string.Empty;
    [JsonPropertyName("extra_count")] public int ExtraCount { get; init; }
    [JsonPropertyName("affects_me")] public ImmutableArray<string> AffectsMe { get; init; } = ImmutableArray<string>.Empty;
}

public sealed record AlertRecord
{
    [JsonPropertyName("id")] public string Id { get; init; } = string.Empty;
    [JsonPropertyName("kind")] public string Kind { get; init; } = string.Empty;
    [JsonPropertyName("severity")] public string Severity { get; init; } = string.Empty;
    [JsonPropertyName("state")] public string State { get; init; } = string.Empty;
    [JsonPropertyName("source")] public string Source { get; init; } = string.Empty;
    [JsonPropertyName("subject_ref")] public string SubjectRef { get; init; } = string.Empty;
    [JsonPropertyName("title_key")] public string TitleKey { get; init; } = string.Empty;
    [JsonPropertyName("params")] public ImmutableDictionary<string, string> Params { get; init; } = ImmutableDictionary<string, string>.Empty;
    [JsonPropertyName("created_at")] public long CreatedAt { get; init; }
    [JsonPropertyName("last_seen_at")] public long LastSeenAt { get; init; }
    [JsonPropertyName("count")] public int Count { get; init; }
    [JsonPropertyName("routed_to")] public MemberRefState? RoutedTo { get; init; }
    [JsonPropertyName("escalation_level")] public int EscalationLevel { get; init; }
    [JsonPropertyName("assigned_to")] public MemberRefState? AssignedTo { get; init; }
    [JsonPropertyName("acked_by")] public MemberRefState? AckedBy { get; init; }
    [JsonPropertyName("acked_at")] public long? AckedAt { get; init; }
    [JsonPropertyName("resolved_by")] public MemberRefState? ResolvedBy { get; init; }
    [JsonPropertyName("resolved_at")] public long? ResolvedAt { get; init; }
    [JsonPropertyName("note")] public string Note { get; init; } = string.Empty;
    [JsonPropertyName("dedupe_key")] public string DedupeKey { get; init; } = string.Empty;
}

public sealed record NodeResourcesState
{
    [JsonPropertyName("cpu_cores")] public int CpuCores { get; init; }
    [JsonPropertyName("mem_bytes")] public long MemBytes { get; init; }
    [JsonPropertyName("disk_free_bytes")] public long DiskFreeBytes { get; init; }
    [JsonPropertyName("disk_total_bytes")] public long DiskTotalBytes { get; init; }
    [JsonPropertyName("load1")] public double Load1 { get; init; }
    [JsonPropertyName("node_time_ms")] public long NodeTimeMs { get; init; }
}

public sealed record NodeCheckState
{
    [JsonPropertyName("key")] public string Key { get; init; } = string.Empty;
    [JsonPropertyName("state")] public string State { get; init; } = string.Empty;
    [JsonPropertyName("detail_key")] public string DetailKey { get; init; } = string.Empty;
    [JsonPropertyName("args")] public ImmutableDictionary<string, string> Args { get; init; } = ImmutableDictionary<string, string>.Empty;
    [JsonPropertyName("at")] public long At { get; init; }
}

public sealed record BuildNodeRecord
{
    [JsonPropertyName("id")] public string Id { get; init; } = string.Empty;
    [JsonPropertyName("name")] public string Name { get; init; } = string.Empty;
    [JsonPropertyName("os")] public string Os { get; init; } = string.Empty;
    [JsonPropertyName("arch")] public string Arch { get; init; } = string.Empty;
    [JsonPropertyName("owner")] public MemberRefState? Owner { get; init; }
    [JsonPropertyName("state")] public string State { get; init; } = string.Empty;
    [JsonPropertyName("capabilities")] public ImmutableArray<string> Capabilities { get; init; } = ImmutableArray<string>.Empty;
    [JsonPropertyName("labels")] public ImmutableArray<string> Labels { get; init; } = ImmutableArray<string>.Empty;
    [JsonPropertyName("pinned_kinds")] public ImmutableArray<string> PinnedKinds { get; init; } = ImmutableArray<string>.Empty;
    [JsonPropertyName("trusted_signing")] public bool TrustedSigning { get; init; }
    [JsonPropertyName("overflow")] public bool Overflow { get; init; }
    [JsonPropertyName("enabled")] public bool Enabled { get; init; }
    [JsonPropertyName("resources")] public NodeResourcesState? Resources { get; init; }
    [JsonPropertyName("last_seen_at")] public long? LastSeenAt { get; init; }
    [JsonPropertyName("version")] public string Version { get; init; } = string.Empty;
    [JsonPropertyName("cert_not_after")] public long? CertNotAfter { get; init; }
    [JsonPropertyName("running_job_id")] public string RunningJobId { get; init; } = string.Empty;
    [JsonPropertyName("checks")] public ImmutableArray<NodeCheckState> Checks { get; init; } = ImmutableArray<NodeCheckState>.Empty;
    [JsonPropertyName("setup_step")] public int? SetupStep { get; init; }
    [JsonPropertyName("clock_skew_ms")] public long? ClockSkewMs { get; init; }
    [JsonPropertyName("health")] public ImmutableArray<string> Health { get; init; } = ImmutableArray<string>.Empty;
    [JsonPropertyName("registered_by")] public string RegisteredBy { get; init; } = string.Empty;
    [JsonPropertyName("created_at")] public long CreatedAt { get; init; }
    [JsonPropertyName("version_row")] public long VersionRow { get; init; }
}

public sealed record TwoPersonRequestRecord
{
    [JsonPropertyName("id")] public string Id { get; init; } = string.Empty;
    [JsonPropertyName("action")] public string Action { get; init; } = string.Empty;
    [JsonPropertyName("target")] public string Target { get; init; } = string.Empty;
    [JsonPropertyName("summary")] public string Summary { get; init; } = string.Empty;
    [JsonPropertyName("initiator")] public MemberRefState? Initiator { get; init; }
    [JsonPropertyName("initiated_at")] public long InitiatedAt { get; init; }
    [JsonPropertyName("expires_at")] public long ExpiresAt { get; init; }
    [JsonPropertyName("needs_super_admin")] public bool NeedsSuperAdmin { get; init; }
    [JsonPropertyName("state")] public string State { get; init; } = string.Empty;
    [JsonPropertyName("second")] public MemberRefState? Second { get; init; }
    [JsonPropertyName("second_at")] public long? SecondAt { get; init; }
    [JsonPropertyName("solo_due_at")] public long? SoloDueAt { get; init; }
    [JsonPropertyName("result")] public string Result { get; init; } = string.Empty;
}

public sealed record HubGuardState
{
    [JsonPropertyName("guard")] public string Guard { get; init; } = string.Empty;
    [JsonPropertyName("level")] public string Level { get; init; } = string.Empty;
    [JsonPropertyName("detail")] public string Detail { get; init; } = string.Empty;
}

public sealed record MissedJobRefState
{
    [JsonPropertyName("job")] public string Job { get; init; } = string.Empty;
    [JsonPropertyName("due_at")] public long DueAt { get; init; }
    [JsonPropertyName("reason")] public string Reason { get; init; } = string.Empty;
}

public sealed record HandoverItemRecord
{
    [JsonPropertyName("id")] public string Id { get; init; } = string.Empty;
    [JsonPropertyName("handover_id")] public string HandoverId { get; init; } = string.Empty;
    [JsonPropertyName("kind")] public string Kind { get; init; } = string.Empty;
    [JsonPropertyName("ref")] public string Ref { get; init; } = string.Empty;
    [JsonPropertyName("summary")] public string Summary { get; init; } = string.Empty;
    [JsonPropertyName("suggested_to")] public MemberRefState? SuggestedTo { get; init; }
    [JsonPropertyName("state")] public string State { get; init; } = string.Empty;
    [JsonPropertyName("resolved_to")] public MemberRefState? ResolvedTo { get; init; }
    [JsonPropertyName("resolved_by")] public string ResolvedBy { get; init; } = string.Empty;
    [JsonPropertyName("resolved_at")] public long? ResolvedAt { get; init; }
    [JsonPropertyName("note")] public string Note { get; init; } = string.Empty;
}

public sealed record HandoverRecord
{
    [JsonPropertyName("handover_id")] public string HandoverId { get; init; } = string.Empty;
    [JsonPropertyName("member_id")] public string MemberId { get; init; } = string.Empty;
    [JsonPropertyName("open_items")] public int OpenItems { get; init; }
    [JsonPropertyName("completed")] public bool Completed { get; init; }
    [JsonPropertyName("items")] public ImmutableArray<HandoverItemRecord> Items { get; init; } = ImmutableArray<HandoverItemRecord>.Empty;
}

public sealed record ExclusiveWindowSettingState
{
    [JsonPropertyName("enabled")] public bool Enabled { get; init; }
    [JsonPropertyName("start")] public string Start { get; init; } = string.Empty;
    [JsonPropertyName("end")] public string End { get; init; } = string.Empty;
    [JsonPropertyName("days")] public ImmutableArray<string> Days { get; init; } = ImmutableArray<string>.Empty;
    [JsonPropertyName("tz")] public string Tz { get; init; } = string.Empty;
}

public sealed record WindowChangedRecord
{
    [JsonPropertyName("setting")] public ExclusiveWindowSettingState? Setting { get; init; }
    [JsonPropertyName("version")] public long Version { get; init; }
    [JsonPropertyName("by")] public string By { get; init; } = string.Empty;
    [JsonPropertyName("derived_times")] public ImmutableDictionary<string, string> DerivedTimes { get; init; } = ImmutableDictionary<string, string>.Empty;
}

public sealed record TestCheckState
{
    [JsonPropertyName("key")] public string Key { get; init; } = string.Empty;
    [JsonPropertyName("state")] public string State { get; init; } = string.Empty;
    [JsonPropertyName("error_text")] public string ErrorText { get; init; } = string.Empty;
    [JsonPropertyName("duration_ms")] public long DurationMs { get; init; }
    [JsonPropertyName("facts")] public ImmutableDictionary<string, string> Facts { get; init; } = ImmutableDictionary<string, string>.Empty;
}

public sealed record TestResultState
{
    [JsonPropertyName("test_id")] public string TestId { get; init; } = string.Empty;
    [JsonPropertyName("state")] public string State { get; init; } = string.Empty;
    [JsonPropertyName("checks")] public ImmutableArray<TestCheckState> Checks { get; init; } = ImmutableArray<TestCheckState>.Empty;
    [JsonPropertyName("started_at")] public long StartedAt { get; init; }
    [JsonPropertyName("ended_at")] public long? EndedAt { get; init; }
    [JsonPropertyName("summary")] public string Summary { get; init; } = string.Empty;
}

public sealed record TestRecord
{
    [JsonPropertyName("test_id")] public string TestId { get; init; } = string.Empty;
    [JsonPropertyName("kind")] public string Kind { get; init; } = string.Empty;
    [JsonPropertyName("subject_id")] public string SubjectId { get; init; } = string.Empty;
    [JsonPropertyName("result")] public TestResultState? Result { get; init; }
}

public sealed record BackupTargetRecord
{
    [JsonPropertyName("id")] public string Id { get; init; } = string.Empty;
    [JsonPropertyName("name")] public string Name { get; init; } = string.Empty;
    [JsonPropertyName("kind")] public string Kind { get; init; } = string.Empty;
    [JsonPropertyName("secret_set")] public bool SecretSet { get; init; }
    [JsonPropertyName("extra_recipients")] public ImmutableArray<string> ExtraRecipients { get; init; } = ImmutableArray<string>.Empty;
    [JsonPropertyName("enabled")] public bool Enabled { get; init; }
    [JsonPropertyName("last_test")] public TestResultState? LastTest { get; init; }
    [JsonPropertyName("last_backup_at")] public long? LastBackupAt { get; init; }
    [JsonPropertyName("last_restore_test")] public TestResultState? LastRestoreTest { get; init; }
    [JsonPropertyName("version")] public long Version { get; init; }
}

public sealed record StorageStatusRecord
{
    [JsonPropertyName("archive_status")] public string ArchiveStatus { get; init; } = string.Empty;
    [JsonPropertyName("last_push_at")] public long? LastPushAt { get; init; }
    [JsonPropertyName("lag_seconds")] public long? LagSeconds { get; init; }
    [JsonPropertyName("targets")] public ImmutableArray<BackupTargetRecord> Targets { get; init; } = ImmutableArray<BackupTargetRecord>.Empty;
}

public sealed record CloudRunnerRecord
{
    [JsonPropertyName("id")] public string Id { get; init; } = string.Empty;
    [JsonPropertyName("name")] public string Name { get; init; } = string.Empty;
    [JsonPropertyName("provider")] public string Provider { get; init; } = string.Empty;
    [JsonPropertyName("repository")] public string Repository { get; init; } = string.Empty;
    [JsonPropertyName("labels")] public ImmutableArray<string> Labels { get; init; } = ImmutableArray<string>.Empty;
    [JsonPropertyName("secret_set")] public bool SecretSet { get; init; }
    [JsonPropertyName("cost_per_minute_note")] public string CostPerMinuteNote { get; init; } = string.Empty;
    [JsonPropertyName("spend_cap_micro")] public long? SpendCapMicro { get; init; }
    [JsonPropertyName("spend_month_micro")] public long SpendMonthMicro { get; init; }
    [JsonPropertyName("enabled")] public bool Enabled { get; init; }
    [JsonPropertyName("last_test")] public TestResultState? LastTest { get; init; }
    [JsonPropertyName("version")] public long Version { get; init; }
}

public sealed record SettingChangedRecord
{
    [JsonPropertyName("key")] public string Key { get; init; } = string.Empty;
    [JsonPropertyName("scope")] public string Scope { get; init; } = string.Empty;
    [JsonPropertyName("old_json")] public string OldJson { get; init; } = string.Empty;
    [JsonPropertyName("new_json")] public string NewJson { get; init; } = string.Empty;
    [JsonPropertyName("version")] public long Version { get; init; }
    [JsonPropertyName("by")] public string By { get; init; } = string.Empty;
}

public sealed record PrivacyAckRecord
{
    [JsonPropertyName("member_id")] public string MemberId { get; init; } = string.Empty;
    [JsonPropertyName("version")] public int Version { get; init; }
    [JsonPropertyName("client")] public string Client { get; init; } = string.Empty;
    [JsonPropertyName("device_id")] public string DeviceId { get; init; } = string.Empty;
}

public sealed record WindowsSigningConfigState
{
    [JsonPropertyName("pfx_devinfo_path")] public string PfxDevinfoPath { get; init; } = string.Empty;
    [JsonPropertyName("thumbprint")] public string Thumbprint { get; init; } = string.Empty;
    [JsonPropertyName("timestamp_url")] public string TimestampUrl { get; init; } = string.Empty;
    [JsonPropertyName("external_endpoint")] public string ExternalEndpoint { get; init; } = string.Empty;
    [JsonPropertyName("external_secret_ref")] public string ExternalSecretRef { get; init; } = string.Empty;
}

public sealed record WindowsSigningProviderRecord
{
    [JsonPropertyName("provider")] public string Provider { get; init; } = string.Empty;
    [JsonPropertyName("label_key")] public string LabelKey { get; init; } = string.Empty;
    [JsonPropertyName("publisher_subject")] public string PublisherSubject { get; init; } = string.Empty;
    [JsonPropertyName("cert_expires_at")] public long? CertExpiresAt { get; init; }
    [JsonPropertyName("last_test")] public TestResultState? LastTest { get; init; }
    [JsonPropertyName("config")] public WindowsSigningConfigState? Config { get; init; }
    [JsonPropertyName("version")] public long Version { get; init; }
}

public sealed record DeveloperAccountRecord
{
    [JsonPropertyName("id")] public string Id { get; init; } = string.Empty;
    [JsonPropertyName("platform")] public string Platform { get; init; } = string.Empty;
    [JsonPropertyName("account_key")] public string AccountKey { get; init; } = string.Empty;
    [JsonPropertyName("status")] public string Status { get; init; } = string.Empty;
    [JsonPropertyName("last_check")] public TestResultState? LastCheck { get; init; }
    [JsonPropertyName("confirmed_by")] public MemberRefState? ConfirmedBy { get; init; }
    [JsonPropertyName("confirmed_at")] public long? ConfirmedAt { get; init; }
    [JsonPropertyName("version")] public long Version { get; init; }
}

public sealed record TeamMirrorState
{
    [JsonPropertyName("enabled")] public bool Enabled { get; init; }
    [JsonPropertyName("org")] public string Org { get; init; } = string.Empty;
    [JsonPropertyName("team")] public string Team { get; init; } = string.Empty;
}

public sealed record DevinfoRemoteRecord
{
    [JsonPropertyName("url")] public string Url { get; init; } = string.Empty;
    [JsonPropertyName("auth_kind")] public string AuthKind { get; init; } = string.Empty;
    [JsonPropertyName("secret_set")] public bool SecretSet { get; init; }
    [JsonPropertyName("ssh_public_key")] public string SshPublicKey { get; init; } = string.Empty;
    [JsonPropertyName("host_key_fingerprint")] public string HostKeyFingerprint { get; init; } = string.Empty;
    [JsonPropertyName("team_mirror")] public TeamMirrorState? TeamMirror { get; init; }
    [JsonPropertyName("drift_lines")] public ImmutableArray<string> DriftLines { get; init; } = ImmutableArray<string>.Empty;
    [JsonPropertyName("drift_reported_at")] public long? DriftReportedAt { get; init; }
    [JsonPropertyName("last_test")] public TestResultState? LastTest { get; init; }
    [JsonPropertyName("version")] public long Version { get; init; }
}

public sealed record ChecklistLinkState
{
    [JsonPropertyName("title_key")] public string TitleKey { get; init; } = string.Empty;
    [JsonPropertyName("url")] public string Url { get; init; } = string.Empty;
}

public sealed record ChecklistStepRecord
{
    [JsonPropertyName("run_id")] public string RunId { get; init; } = string.Empty;
    [JsonPropertyName("index")] public int Index { get; init; }
    [JsonPropertyName("key")] public string Key { get; init; } = string.Empty;
    [JsonPropertyName("status")] public string Status { get; init; } = string.Empty;
    [JsonPropertyName("description_key")] public string DescriptionKey { get; init; } = string.Empty;
    [JsonPropertyName("links")] public ImmutableArray<ChecklistLinkState> Links { get; init; } = ImmutableArray<ChecklistLinkState>.Empty;
    [JsonPropertyName("command")] public string Command { get; init; } = string.Empty;
    [JsonPropertyName("detail")] public string Detail { get; init; } = string.Empty;
    [JsonPropertyName("auto_detected")] public bool AutoDetected { get; init; }
    [JsonPropertyName("required")] public bool Required { get; init; }
    [JsonPropertyName("updated_at")] public long? UpdatedAt { get; init; }
}

public sealed record ChecklistRunRecord
{
    [JsonPropertyName("id")] public string Id { get; init; } = string.Empty;
    [JsonPropertyName("kind")] public string Kind { get; init; } = string.Empty;
    [JsonPropertyName("subject")] public string Subject { get; init; } = string.Empty;
    [JsonPropertyName("started_by")] public MemberRefState? StartedBy { get; init; }
    [JsonPropertyName("started_at")] public long StartedAt { get; init; }
    [JsonPropertyName("status")] public string Status { get; init; } = string.Empty;
    [JsonPropertyName("ended_at")] public long? EndedAt { get; init; }
    [JsonPropertyName("steps")] public ImmutableArray<ChecklistStepRecord> Steps { get; init; } = ImmutableArray<ChecklistStepRecord>.Empty;
}

public sealed record DevinfoPinRecord
{
    [JsonPropertyName("commit_sha")] public string CommitSha { get; init; } = string.Empty;
    [JsonPropertyName("pinned_by")] public MemberRefState? PinnedBy { get; init; }
    [JsonPropertyName("pinned_at")] public long PinnedAt { get; init; }
    [JsonPropertyName("verify_job_id")] public string VerifyJobId { get; init; } = string.Empty;
}

public sealed record CredentialExpiryRecord
{
    [JsonPropertyName("id")] public string Id { get; init; } = string.Empty;
    [JsonPropertyName("kind")] public string Kind { get; init; } = string.Empty;
    [JsonPropertyName("path")] public string Path { get; init; } = string.Empty;
    [JsonPropertyName("app_key")] public string AppKey { get; init; } = string.Empty;
    [JsonPropertyName("platform")] public string Platform { get; init; } = string.Empty;
    [JsonPropertyName("expires_at")] public long? ExpiresAt { get; init; }
    [JsonPropertyName("level")] public string Level { get; init; } = string.Empty;
}

public sealed record SigningEventRecord
{
    [JsonPropertyName("id")] public string Id { get; init; } = string.Empty;
    [JsonPropertyName("job_id")] public string JobId { get; init; } = string.Empty;
    [JsonPropertyName("initiator")] public MemberRefState? Initiator { get; init; }
    [JsonPropertyName("commit_sha")] public string CommitSha { get; init; } = string.Empty;
    [JsonPropertyName("files")] public ImmutableArray<string> Files { get; init; } = ImmutableArray<string>.Empty;
    [JsonPropertyName("purpose")] public string Purpose { get; init; } = string.Empty;
    [JsonPropertyName("result")] public string Result { get; init; } = string.Empty;
    [JsonPropertyName("at")] public long At { get; init; }
}

public sealed record WallLineState
{
    [JsonPropertyName("sender_name")] public string SenderName { get; init; } = string.Empty;
    [JsonPropertyName("text")] public string Text { get; init; } = string.Empty;
    [JsonPropertyName("at")] public long At { get; init; }
    [JsonPropertyName("is_agent")] public bool IsAgent { get; init; }
}

public sealed record WallThreadState
{
    [JsonPropertyName("thread_id")] public string ThreadId { get; init; } = string.Empty;
    [JsonPropertyName("project_id")] public string ProjectId { get; init; } = string.Empty;
    [JsonPropertyName("title")] public string Title { get; init; } = string.Empty;
    [JsonPropertyName("status")] public string Status { get; init; } = string.Empty;
    [JsonPropertyName("active_member_names")] public ImmutableArray<string> ActiveMemberNames { get; init; } = ImmutableArray<string>.Empty;
    [JsonPropertyName("recent")] public ImmutableArray<WallLineState> Recent { get; init; } = ImmutableArray<WallLineState>.Empty;
    [JsonPropertyName("updated_at")] public long UpdatedAt { get; init; }
}

public sealed record WallQueueState
{
    [JsonPropertyName("length")] public int Length { get; init; }
    [JsonPropertyName("running_job_id")] public string RunningJobId { get; init; } = string.Empty;
    [JsonPropertyName("running_title")] public string RunningTitle { get; init; } = string.Empty;
    [JsonPropertyName("running_route_label")] public string RunningRouteLabel { get; init; } = string.Empty;
    [JsonPropertyName("log_tail")] public ImmutableArray<string> LogTail { get; init; } = ImmutableArray<string>.Empty;
    [JsonPropertyName("heavy_window_start")] public string HeavyWindowStart { get; init; } = string.Empty;
    [JsonPropertyName("heavy_window_end")] public string HeavyWindowEnd { get; init; } = string.Empty;
    [JsonPropertyName("heavy_window_active")] public bool HeavyWindowActive { get; init; }
    [JsonPropertyName("run_now_by_name")] public string RunNowByName { get; init; } = string.Empty;
    [JsonPropertyName("run_now_at")] public long? RunNowAt { get; init; }
}

public sealed record WallProjectState
{
    [JsonPropertyName("project_id")] public string ProjectId { get; init; } = string.Empty;
    [JsonPropertyName("name")] public string Name { get; init; } = string.Empty;
    [JsonPropertyName("stage")] public string Stage { get; init; } = string.Empty;
    [JsonPropertyName("open_threads")] public int OpenThreads { get; init; }
    [JsonPropertyName("running_turns")] public int RunningTurns { get; init; }
}

/// <summary>Proto-to-canonical-record conversion helpers matching backend/internal/stream/reducers/types.go.</summary>
internal static class ProtoConverters
{
    public static long? Opt(bool has, long value) => has ? value : null;
    public static int? Opt(bool has, int value) => has ? value : null;

    public static ImmutableArray<string> ToStrings(IEnumerable<string>? items)
        => items is null ? ImmutableArray<string>.Empty : items.ToImmutableArray();

    public static ImmutableArray<long> ToLongs(IEnumerable<long>? items)
        => items is null ? ImmutableArray<long>.Empty : items.ToImmutableArray();

    public static ImmutableDictionary<string, string> ToStringMap(IDictionary<string, string>? map)
        => map is null || map.Count == 0
            ? ImmutableDictionary<string, string>.Empty
            : map.ToImmutableDictionary(StringComparer.Ordinal);

    public static ImmutableDictionary<string, bool> ToBoolMap(IDictionary<string, bool>? map)
        => map is null || map.Count == 0
            ? ImmutableDictionary<string, bool>.Empty
            : map.ToImmutableDictionary(StringComparer.Ordinal);

    public static MemberRefState? FromMemberRef(MemberRef? m) => m is null
        ? null
        : new MemberRefState { MemberId = m.MemberId, Name = m.Name };

    public static BlobRefState? FromBlobRef(BlobRef? b) => b is null
        ? null
        : new BlobRefState
        {
            Sha256 = b.Sha256,
            SizeBytes = b.SizeBytes,
            ContentType = b.ContentType,
            Name = b.Name,
        };

    public static ImmutableArray<AttachmentState> FromAttachments(IEnumerable<Attachment>? list)
        => list is null
            ? ImmutableArray<AttachmentState>.Empty
            : list.Select(a => new AttachmentState
            {
                Blob = FromBlobRef(a.Blob),
                PreviewSha256 = a.PreviewSha256,
            }).ToImmutableArray();

    public static ImmutableArray<ReactionState> FromReactions(IEnumerable<Reaction>? list)
        => list is null
            ? ImmutableArray<ReactionState>.Empty
            : list.Select(r => new ReactionState
            {
                Emoji = r.Emoji,
                MemberIds = ToStrings(r.MemberIds),
            }).ToImmutableArray();

    public static MessageRecord FromMessage(Message? m) => m is null
        ? new MessageRecord()
        : new MessageRecord
        {
            Id = m.Id,
            ThreadId = m.ThreadId,
            Seq = m.Seq,
            SenderId = m.SenderId,
            ClientMsgId = m.ClientMsgId,
            Kind = ProtoEnumName.Get(m.Kind),
            Mode = ProtoEnumName.Get(m.Mode),
            State = ProtoEnumName.Get(m.State),
            Text = m.Text,
            Attachments = FromAttachments(m.Attachments),
            TurnId = m.TurnId,
            CreatedAt = m.CreatedAt,
            Reactions = FromReactions(m.Reactions),
            ReplyToId = m.ReplyToId,
        };

    public static ThreadRecord? FromThread(ProtoThread? t) => t is null
        ? null
        : new ThreadRecord
        {
            Id = t.Id,
            ProjectId = t.ProjectId,
            Visibility = ProtoEnumName.Get(t.Visibility),
            CreatorId = t.CreatorId,
            Title = t.Title,
            Status = ProtoEnumName.Get(t.Status),
            BackendOverride = t.BackendOverride,
            RepositoryId = t.RepositoryId,
            Branch = t.Branch,
            ParentThreadId = t.ParentThreadId,
            ParentSeq = t.ParentSeq,
            BudgetCapMicro = Opt(t.HasBudgetCapMicro, t.BudgetCapMicro),
            LastSeq = t.LastSeq,
            CreatedAt = t.CreatedAt,
            UpdatedAt = t.UpdatedAt,
            QueuedMessages = t.QueuedMessages,
            WaitingReason = t.WaitingReason,
            Unread = t.Unread,
        };

    public static TurnRecord? FromTurn(Turn? t) => t is null
        ? null
        : new TurnRecord
        {
            Id = t.Id,
            ThreadId = t.ThreadId,
            InitiatorId = t.InitiatorId,
            CosenderIds = ToStrings(t.CosenderIds),
            State = ProtoEnumName.Get(t.State),
            Backend = t.Backend,
            Profile = t.Profile,
            Model = t.Model,
            Effort = t.Effort,
            StartedAt = Opt(t.HasStartedAt, t.StartedAt),
            EndedAt = Opt(t.HasEndedAt, t.EndedAt),
            TokensIn = t.TokensIn,
            TokensOut = t.TokensOut,
            CostMicro = t.CostMicro,
            EndReason = t.EndReason,
            MergedMessageSeqs = ToLongs(t.MergedMessageSeqs),
        };

    public static RouteState? FromRoute(Route? r) => r is null
        ? null
        : new RouteState
        {
            Kind = ProtoEnumName.Get(r.Kind),
            NodeId = r.NodeId,
            NodeName = r.NodeName,
            CloudRunnerId = r.CloudRunnerId,
            CloudRunnerName = r.CloudRunnerName,
            Label = r.Label,
            ReasonKey = r.ReasonKey,
        };

    public static SignedWithState? FromSignedWith(SignedWith? s) => s is null
        ? null
        : new SignedWithState
        {
            AppKey = s.AppKey,
            Method = s.Method,
            DevinfoCommit = s.DevinfoCommit,
            Label = s.Label,
        };

    public static ManualWindowState? FromManualWindow(ManualWindow? m) => m is null
        ? null
        : new ManualWindowState { By = m.By, ByName = m.ByName, At = m.At };

    public static ImmutableArray<ArtifactState> FromArtifacts(IEnumerable<Artifact>? list)
        => list is null
            ? ImmutableArray<ArtifactState>.Empty
            : list.Select(a => new ArtifactState
            {
                Name = a.Name,
                Sha256 = a.Sha256,
                SizeBytes = a.SizeBytes,
                RetentionClass = a.RetentionClass,
            }).ToImmutableArray();

    public static BuildJobRecord FromBuildJob(BuildJob? j) => j is null
        ? new BuildJobRecord()
        : new BuildJobRecord
        {
            Id = j.Id,
            Kind = ProtoEnumName.Get(j.Kind),
            ProjectId = j.ProjectId,
            ThreadId = j.ThreadId,
            TurnId = j.TurnId,
            InitiatorId = j.InitiatorId,
            Priority = ProtoEnumName.Get(j.Priority),
            State = ProtoEnumName.Get(j.State),
            EnqueuedAt = j.EnqueuedAt,
            StartedAt = Opt(j.HasStartedAt, j.StartedAt),
            EndedAt = Opt(j.HasEndedAt, j.EndedAt),
            Cmd = j.Cmd,
            CwdRel = j.CwdRel,
            SrcCommit = j.SrcCommit,
            TimeoutS = j.TimeoutS,
            ExitCode = Opt(j.HasExitCode, j.ExitCode),
            Summary = j.Summary,
            Artifacts = FromArtifacts(j.Artifacts),
            ReplacedBy = j.ReplacedBy,
            ResourceClass = ProtoEnumName.Get(j.ResourceClass),
            Route = FromRoute(j.Route),
            NodeId = j.NodeId,
            NodeName = j.NodeName,
            RanOn = j.RanOn,
            WaitingReason = j.WaitingReason,
            NeedsSigning = j.NeedsSigning,
            SignedWith = FromSignedWith(j.SignedWith),
            BuildNumber = Opt(j.HasBuildNumber, j.BuildNumber),
            RetryOf = j.RetryOf,
            EndReason = j.EndReason,
            Position = j.Position,
            EtaAt = Opt(j.HasEtaAt, j.EtaAt),
            NodeRequired = j.NodeRequired,
            ManualWindow = FromManualWindow(j.ManualWindow),
            HeavyType = j.HeavyType,
            Requires = ToStrings(j.Requires),
            Title = j.Title,
            AppKey = j.AppKey,
            Channel = j.Channel,
        };

    public static BuildJobRecord ApplyBuildJobPayload(BuildJobRecord? existing, BuildJobPayload p, string kind)
    {
        BuildJobRecord rec;
        if (p.Job is not null)
        {
            rec = FromBuildJob(p.Job);
            if (existing is not null)
            {
                rec = rec with
                {
                    ProgressPercent = existing.ProgressPercent,
                    ProgressLabel = existing.ProgressLabel,
                };
            }
        }
        else if (existing is not null)
        {
            rec = existing;
        }
        else
        {
            rec = new BuildJobRecord();
        }

        if (p.Position != 0 || string.Equals(kind, "build.job.position", StringComparison.Ordinal))
        {
            rec = rec with { Position = p.Position };
        }

        if (kind is "build.job.queued" or "build.job.position")
        {
            rec = rec with { EtaAt = Opt(p.HasEtaAt, p.EtaAt) };
        }
        else if (p.HasEtaAt)
        {
            rec = rec with { EtaAt = p.EtaAt };
        }

        if (p.Route is not null)
        {
            rec = rec with { Route = FromRoute(p.Route) };
        }

        if (string.Equals(kind, "build.job.started", StringComparison.Ordinal) &&
            (string.IsNullOrEmpty(rec.State) || rec.State == ProtoEnumName.Get(JobState.Unspecified)))
        {
            rec = rec with { State = ProtoEnumName.Get(JobState.Running) };
        }

        if (string.Equals(kind, "build.job.progress", StringComparison.Ordinal))
        {
            rec = rec with
            {
                ProgressPercent = Opt(p.HasPercent, p.Percent),
                ProgressLabel = p.Label,
            };
        }

        if (string.Equals(kind, "build.job.ended", StringComparison.Ordinal))
        {
            rec = rec with
            {
                Summary = !string.IsNullOrEmpty(p.Summary) ? p.Summary : rec.Summary,
                ProgressPercent = null,
                ProgressLabel = string.Empty,
            };
        }

        return rec;
    }

    public static BuildJobRecord ApplyBuildJobRouted(BuildJobRecord job, BuildJobRouted p)
    {
        var updated = job;
        if (p.Route is not null)
        {
            updated = updated with
            {
                Route = FromRoute(p.Route),
                NodeId = !string.IsNullOrEmpty(p.Route.NodeId) ? p.Route.NodeId : updated.NodeId,
                NodeName = !string.IsNullOrEmpty(p.Route.NodeName) ? p.Route.NodeName : updated.NodeName,
            };
        }

        if (!string.IsNullOrEmpty(p.Node) && string.IsNullOrEmpty(updated.NodeName))
        {
            updated = updated with { NodeName = p.Node };
        }

        return updated with { NodeRequired = p.NodeRequired };
    }

    public static QueueStatusState? FromQueueStatus(QueueStatus? s) => s is null
        ? null
        : new QueueStatusState
        {
            Paused = s.Paused,
            PausedBy = s.PausedBy,
            PausedAt = Opt(s.HasPausedAt, s.PausedAt),
            Length = s.Length,
            RunningJobId = s.RunningJobId,
            ManualWindow = FromManualWindow(s.ManualWindow),
        };

    public static SignOffRequestRecord FromSignOff(SignOffRequest? s) => s is null
        ? new SignOffRequestRecord()
        : new SignOffRequestRecord
        {
            RequestId = s.RequestId,
            JobId = s.JobId,
            ThreadId = s.ThreadId,
            AppKey = s.AppKey,
            Version = s.Version,
            BuildNumber = s.BuildNumber,
            Kind = s.Kind,
            RequiredSigners = s.RequiredSigners,
            Signers = s.Signers.Select(r => new MemberRefState { MemberId = r.MemberId, Name = r.Name }).ToImmutableArray(),
            State = ProtoEnumName.Get(s.State),
            ExpiresAt = s.ExpiresAt,
        };

    public static RoleGrantRecord FromRoleGrant(RoleGrant? g) => g is null
        ? new RoleGrantRecord()
        : new RoleGrantRecord
        {
            MemberId = g.MemberId,
            Role = ProtoEnumName.Get(g.Role),
            Scope = g.Scope,
            GrantedBy = g.GrantedBy,
            GrantedAt = g.GrantedAt,
            ExpiresAt = Opt(g.HasExpiresAt, g.ExpiresAt),
            Reason = g.Reason,
            GrantId = g.GrantId,
        };

    public static MemberRecord? FromMember(Member? m) => m is null
        ? null
        : new MemberRecord
        {
            Id = m.Id,
            Name = m.Name,
            Status = ProtoEnumName.Get(m.Status),
            FeishuOpenId = m.FeishuOpenId,
            FeishuUnionId = m.FeishuUnionId,
            Language = m.Language,
            GitName = m.GitName,
            GitEmail = m.GitEmail,
            GithubLogin = m.GithubLogin,
            DepartmentId = m.DepartmentId,
            DepartmentName = m.DepartmentName,
            ProvisionedBy = m.ProvisionedBy,
            ProvisionedAt = Opt(m.HasProvisionedAt, m.ProvisionedAt),
            DeactivatedAt = Opt(m.HasDeactivatedAt, m.DeactivatedAt),
            DeactivatedBy = m.DeactivatedBy,
            LastSignInAt = Opt(m.HasLastSignInAt, m.LastSignInAt),
            Roles = m.Roles.Select(FromRoleGrant).ToImmutableArray(),
            ProjectIds = ToStrings(m.ProjectIds),
            IsOwner = m.IsOwner,
            Version = m.Version,
            FocusUntil = Opt(m.HasFocusUntil, m.FocusUntil),
        };

    public static OwnershipTransferRecord? FromOwnershipTransfer(OwnershipTransfer? t) => t is null
        ? null
        : new OwnershipTransferRecord
        {
            Id = t.Id,
            From = FromMemberRef(t.From),
            To = FromMemberRef(t.To),
            StartedAt = t.StartedAt,
            ExpiresAt = t.ExpiresAt,
            State = ProtoEnumName.Get(t.State),
            ResolvedAt = Opt(t.HasResolvedAt, t.ResolvedAt),
        };

    public static TestResultState? FromTestResult(TestResult? tr) => tr is null
        ? null
        : new TestResultState
        {
            TestId = tr.TestId,
            State = ProtoEnumName.Get(tr.State),
            Checks = tr.Checks.Select(c => new TestCheckState
            {
                Key = c.Key,
                State = ProtoEnumName.Get(c.State),
                ErrorText = c.ErrorText,
                DurationMs = c.DurationMs,
                Facts = ToStringMap(c.Facts),
            }).ToImmutableArray(),
            StartedAt = tr.StartedAt,
            EndedAt = Opt(tr.HasEndedAt, tr.EndedAt),
            Summary = tr.Summary,
        };

    public static ImmutableArray<T> Upsert<T>(ImmutableArray<T> list, T item, Func<T, bool> predicate)
    {
        for (var i = 0; i < list.Length; i++)
        {
            if (predicate(list[i]))
            {
                return list.SetItem(i, item);
            }
        }

        return list.Add(item);
    }

    public static ImmutableArray<T> RemoveWhere<T>(ImmutableArray<T> list, Func<T, bool> predicate)
    {
        var builder = ImmutableArray.CreateBuilder<T>(list.Length);
        foreach (var item in list)
        {
            if (!predicate(item))
            {
                builder.Add(item);
            }
        }

        return builder.ToImmutable();
    }
}
