package com.guildhall.core.model

import kotlinx.serialization.ExperimentalSerializationApi
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.encodeToJsonElement

/**
 * Deterministic stream protocol outcome strings matching `contracts/conformance/schema.json`.
 */
object ReduceOutcome {
    const val NONE = ""
    const val SNAPSHOT = "snapshot"
    const val APPLIED = "applied"
    const val DUPLICATE = "duplicate"
    const val GAP = "gap"
    const val RESYNC = "resync"
    const val AWAITING_RESYNC = "awaiting_resync"
    const val UNKNOWN_EVENT = "unknown_event"
    const val EPHEMERAL = "ephemeral"
    const val HUB_STATUS = "hub_status"
    const val IGNORED = "ignored"
    const val IGNORED_TOPIC = "ignored_topic"
}

/**
 * Common stream protocol state shared by every topic reducer (Dev Plan §2.4, §2.7, ADR 0055).
 */
interface TopicState {
    val topic: String
    val lastSeq: Long
    val hasSnapshot: Boolean
    val needsResync: Boolean
    val resyncReason: String
    val resyncFromSeq: Long
    val lastOutcome: String
}

data class BaseState(
    val topic: String = "",
    val lastSeq: Long = 0L,
    val hasSnapshot: Boolean = false,
    val needsResync: Boolean = false,
    val resyncReason: String = "",
    val resyncFromSeq: Long = 0L,
    val lastOutcome: String = ReduceOutcome.NONE,
)

@Serializable
data class MemberRefState(
    @SerialName("member_id") val memberId: String = "",
    @SerialName("name") val name: String = "",
)

@Serializable
data class BlobRefState(
    @SerialName("sha256") val sha256: String = "",
    @SerialName("size_bytes") val sizeBytes: Long = 0L,
    @SerialName("content_type") val contentType: String = "",
    @SerialName("name") val name: String = "",
)

@Serializable
data class AttachmentState(
    @SerialName("blob") val blob: BlobRefState? = null,
    @SerialName("preview_sha256") val previewSha256: String = "",
)

@Serializable
data class ReactionState(
    @SerialName("emoji") val emoji: String = "",
    @SerialName("member_ids") val memberIds: List<String> = emptyList(),
)

@Serializable
data class MessageRecord(
    @SerialName("id") val id: String = "",
    @SerialName("thread_id") val threadId: String = "",
    @SerialName("seq") val seq: Long = 0L,
    @SerialName("sender_id") val senderId: String = "",
    @SerialName("client_msg_id") val clientMsgId: String = "",
    @SerialName("kind") val kind: String = "",
    @SerialName("mode") val mode: String = "",
    @SerialName("state") val state: String = "",
    @SerialName("text") val text: String = "",
    @SerialName("attachments") val attachments: List<AttachmentState> = emptyList(),
    @SerialName("turn_id") val turnId: String = "",
    @SerialName("created_at") val createdAt: Long = 0L,
    @SerialName("reactions") val reactions: List<ReactionState> = emptyList(),
    @SerialName("reply_to_id") val replyToId: String = "",
)

@Serializable
data class ThreadRecord(
    @SerialName("id") val id: String = "",
    @SerialName("project_id") val projectId: String = "",
    @SerialName("visibility") val visibility: String = "",
    @SerialName("creator_id") val creatorId: String = "",
    @SerialName("title") val title: String = "",
    @SerialName("status") val status: String = "",
    @SerialName("backend_override") val backendOverride: String = "",
    @SerialName("repository_id") val repositoryId: String = "",
    @SerialName("branch") val branch: String = "",
    @SerialName("parent_thread_id") val parentThreadId: String = "",
    @SerialName("parent_seq") val parentSeq: Long = 0L,
    @SerialName("budget_cap_micro") val budgetCapMicro: Long? = null,
    @SerialName("last_seq") val lastSeq: Long = 0L,
    @SerialName("created_at") val createdAt: Long = 0L,
    @SerialName("updated_at") val updatedAt: Long = 0L,
    @SerialName("queued_messages") val queuedMessages: Int = 0,
    @SerialName("waiting_reason") val waitingReason: String = "",
    @SerialName("unread") val unread: Long = 0L,
)

@Serializable
data class TurnRecord(
    @SerialName("id") val id: String = "",
    @SerialName("thread_id") val threadId: String = "",
    @SerialName("initiator_id") val initiatorId: String = "",
    @SerialName("cosender_ids") val cosenderIds: List<String> = emptyList(),
    @SerialName("state") val state: String = "",
    @SerialName("backend") val backend: String = "",
    @SerialName("profile") val profile: String = "",
    @SerialName("model") val model: String = "",
    @SerialName("effort") val effort: String = "",
    @SerialName("started_at") val startedAt: Long? = null,
    @SerialName("ended_at") val endedAt: Long? = null,
    @SerialName("tokens_in") val tokensIn: Long = 0L,
    @SerialName("tokens_out") val tokensOut: Long = 0L,
    @SerialName("cost_micro") val costMicro: Long = 0L,
    @SerialName("end_reason") val endReason: String = "",
    @SerialName("merged_message_seqs") val mergedMessageSeqs: List<Long> = emptyList(),
)

@Serializable
data class TurnWaitingDetailState(
    @SerialName("window_end_at") val windowEndAt: Long? = null,
    @SerialName("window_start_at") val windowStartAt: Long? = null,
    @SerialName("eta_at") val etaAt: Long? = null,
    @SerialName("expected_duration_s") val expectedDurationS: Long? = null,
    @SerialName("n_ahead") val nAhead: Int? = null,
    @SerialName("started_by_name") val startedByName: String = "",
    @SerialName("action_key") val actionKey: String = "",
    @SerialName("lock_resource") val lockResource: String = "",
    @SerialName("job_id") val jobId: String = "",
)

@Serializable
data class TurnWaitingState(
    @SerialName("turn_id") val turnId: String = "",
    @SerialName("reason") val reason: String = "",
    @SerialName("detail") val detail: TurnWaitingDetailState? = null,
)

@Serializable
data class StreamingTextState(
    @SerialName("turn_id") val turnId: String = "",
    @SerialName("item_id") val itemId: String = "",
    @SerialName("kind") val kind: String = "",
    @SerialName("text") val text: String = "",
)

@Serializable
data class PlanStepState(
    @SerialName("title") val title: String = "",
    @SerialName("state") val state: String = "",
)

@Serializable
data class AgentToolState(
    @SerialName("turn_id") val turnId: String = "",
    @SerialName("call_id") val callId: String = "",
    @SerialName("tool") val tool: String = "",
    @SerialName("title") val title: String = "",
    @SerialName("input_summary") val inputSummary: String = "",
    @SerialName("output_summary") val outputSummary: String = "",
    @SerialName("state") val state: String = "",
    @SerialName("exit_code") val exitCode: Int? = null,
    @SerialName("terminal_output_base64") val terminalOutputBase64: String = "",
)

@Serializable
data class AgentFileChangeState(
    @SerialName("turn_id") val turnId: String = "",
    @SerialName("path") val path: String = "",
    @SerialName("change") val change: String = "",
    @SerialName("additions") val additions: Int = 0,
    @SerialName("deletions") val deletions: Int = 0,
)

@Serializable
data class AgentQuestionState(
    @SerialName("turn_id") val turnId: String = "",
    @SerialName("question") val question: String = "",
    @SerialName("options") val options: List<String> = emptyList(),
)

@Serializable
data class ApprovalState(
    @SerialName("approval_id") val approvalId: String = "",
    @SerialName("category") val category: String = "",
    @SerialName("state") val state: String = "",
    @SerialName("feishu_instance") val feishuInstance: String = "",
    @SerialName("deadline") val deadline: Long? = null,
    @SerialName("summary") val summary: String = "",
)

@Serializable
data class LockState(
    @SerialName("resource") val resource: String = "",
    @SerialName("state") val state: String = "",
    @SerialName("holder_turn_id") val holderTurnId: String = "",
    @SerialName("fencing_token") val fencingToken: Long = 0L,
    @SerialName("waiting_turn_id") val waitingTurnId: String = "",
)

@Serializable
data class SideEffectRecord(
    @SerialName("id") val id: String = "",
    @SerialName("origin_kind") val originKind: String = "",
    @SerialName("origin_id") val originId: String = "",
    @SerialName("thread_id") val threadId: String = "",
    @SerialName("initiator_id") val initiatorId: String = "",
    @SerialName("kind") val kind: String = "",
    @SerialName("target") val target: String = "",
    @SerialName("state") val state: String = "",
    @SerialName("attempts") val attempts: Int = 0,
    @SerialName("result") val result: String = "",
    @SerialName("created_at") val createdAt: Long = 0L,
    @SerialName("updated_at") val updatedAt: Long = 0L,
    @SerialName("resolved_by") val resolvedBy: String = "",
    @SerialName("resolution") val resolution: String = "",
)

@Serializable
data class CatchUpCardState(
    @SerialName("thread_id") val threadId: String = "",
    @SerialName("text") val text: String = "",
    @SerialName("updated_at") val updatedAt: Long = 0L,
    @SerialName("updated_by") val updatedBy: String = "",
    @SerialName("version") val version: Long = 0L,
    @SerialName("covers_up_to_seq") val coversUpToSeq: Long = 0L,
)

@Serializable
data class DecisionRecord(
    @SerialName("id") val id: String = "",
    @SerialName("thread_id") val threadId: String = "",
    @SerialName("message_id") val messageId: String = "",
    @SerialName("what") val what: String = "",
    @SerialName("why") val why: String = "",
    @SerialName("who") val who: String = "",
    @SerialName("at") val at: Long = 0L,
)

@Serializable
data class InterruptedState(
    @SerialName("confirmed") val confirmed: List<String> = emptyList(),
    @SerialName("uncertain") val uncertain: List<String> = emptyList(),
)

@Serializable
data class MemberPresenceState(
    @SerialName("member_id") val memberId: String = "",
    @SerialName("state") val state: String = "",
)

@Serializable
data class RouteState(
    @SerialName("kind") val kind: String = "",
    @SerialName("node_id") val nodeId: String = "",
    @SerialName("node_name") val nodeName: String = "",
    @SerialName("cloud_runner_id") val cloudRunnerId: String = "",
    @SerialName("cloud_runner_name") val cloudRunnerName: String = "",
    @SerialName("label") val label: String = "",
    @SerialName("reason_key") val reasonKey: String = "",
)

@Serializable
data class SignedWithState(
    @SerialName("app_key") val appKey: String = "",
    @SerialName("method") val method: String = "",
    @SerialName("devinfo_commit") val devinfoCommit: String = "",
    @SerialName("label") val label: String = "",
)

@Serializable
data class ManualWindowState(
    @SerialName("by") val by: String = "",
    @SerialName("by_name") val byName: String = "",
    @SerialName("at") val at: Long = 0L,
)

@Serializable
data class ArtifactState(
    @SerialName("name") val name: String = "",
    @SerialName("sha256") val sha256: String = "",
    @SerialName("size_bytes") val sizeBytes: Long = 0L,
    @SerialName("retention_class") val retentionClass: String = "",
)

@Serializable
data class BuildJobRecord(
    @SerialName("id") val id: String = "",
    @SerialName("kind") val kind: String = "",
    @SerialName("project_id") val projectId: String = "",
    @SerialName("thread_id") val threadId: String = "",
    @SerialName("turn_id") val turnId: String = "",
    @SerialName("initiator_id") val initiatorId: String = "",
    @SerialName("priority") val priority: String = "",
    @SerialName("state") val state: String = "",
    @SerialName("enqueued_at") val enqueuedAt: Long = 0L,
    @SerialName("started_at") val startedAt: Long? = null,
    @SerialName("ended_at") val endedAt: Long? = null,
    @SerialName("cmd") val cmd: String = "",
    @SerialName("cwd_rel") val cwdRel: String = "",
    @SerialName("src_commit") val srcCommit: String = "",
    @SerialName("timeout_s") val timeoutS: Int = 0,
    @SerialName("exit_code") val exitCode: Int? = null,
    @SerialName("summary") val summary: String = "",
    @SerialName("artifacts") val artifacts: List<ArtifactState> = emptyList(),
    @SerialName("replaced_by") val replacedBy: String = "",
    @SerialName("resource_class") val resourceClass: String = "",
    @SerialName("route") val route: RouteState? = null,
    @SerialName("node_id") val nodeId: String = "",
    @SerialName("node_name") val nodeName: String = "",
    @SerialName("ran_on") val ranOn: String = "",
    @SerialName("waiting_reason") val waitingReason: String = "",
    @SerialName("needs_signing") val needsSigning: Boolean = false,
    @SerialName("signed_with") val signedWith: SignedWithState? = null,
    @SerialName("build_number") val buildNumber: Long? = null,
    @SerialName("retry_of") val retryOf: String = "",
    @SerialName("end_reason") val endReason: String = "",
    @SerialName("position") val position: Int = 0,
    @SerialName("eta_at") val etaAt: Long? = null,
    @SerialName("node_required") val nodeRequired: Boolean = false,
    @SerialName("manual_window") val manualWindow: ManualWindowState? = null,
    @SerialName("heavy_type") val heavyType: String = "",
    @SerialName("requires") val requires: List<String> = emptyList(),
    @SerialName("title") val title: String = "",
    @SerialName("app_key") val appKey: String = "",
    @SerialName("channel") val channel: String = "",
    @SerialName("progress_percent") val progressPercent: Int? = null,
    @SerialName("progress_label") val progressLabel: String = "",
)

@Serializable
data class QueueStatusState(
    @SerialName("paused") val paused: Boolean = false,
    @SerialName("paused_by") val pausedBy: String = "",
    @SerialName("paused_at") val pausedAt: Long? = null,
    @SerialName("length") val length: Int = 0,
    @SerialName("running_job_id") val runningJobId: String = "",
    @SerialName("manual_window") val manualWindow: ManualWindowState? = null,
)

@Serializable
data class SignOffRequestRecord(
    @SerialName("request_id") val requestId: String = "",
    @SerialName("job_id") val jobId: String = "",
    @SerialName("thread_id") val threadId: String = "",
    @SerialName("app_key") val appKey: String = "",
    @SerialName("version") val version: String = "",
    @SerialName("build_number") val buildNumber: Long = 0L,
    @SerialName("kind") val kind: String = "",
    @SerialName("required_signers") val requiredSigners: Int = 0,
    @SerialName("signers") val signers: List<MemberRefState> = emptyList(),
    @SerialName("state") val state: String = "",
    @SerialName("expires_at") val expiresAt: Long = 0L,
)

@Serializable
data class ProjectRecord(
    @SerialName("id") val id: String = "",
    @SerialName("organization_id") val organizationId: String = "",
    @SerialName("name") val name: String = "",
    @SerialName("stage") val stage: String = "",
    @SerialName("default_backend") val defaultBackend: String = "",
    @SerialName("feishu_group_id") val feishuGroupId: String = "",
    @SerialName("feishu_base_app") val feishuBaseApp: String = "",
    @SerialName("repository_ids") val repositoryIds: List<String> = emptyList(),
    @SerialName("created_at") val createdAt: Long = 0L,
    @SerialName("version") val version: Long = 0L,
    @SerialName("department_id") val departmentId: String = "",
)

@Serializable
data class BoardCardState(
    @SerialName("backlog_item_id") val backlogItemId: String = "",
    @SerialName("column") val column: String = "",
    @SerialName("sort_key") val sortKey: String = "",
    @SerialName("version") val version: Long = 0L,
)

@Serializable
data class SyncConflictState(
    @SerialName("field") val field: String = "",
    @SerialName("local_json") val localJson: String = "",
    @SerialName("remote_json") val remoteJson: String = "",
    @SerialName("base_json") val baseJson: String = "",
)

@Serializable
data class BacklogItemRecord(
    @SerialName("id") val id: String = "",
    @SerialName("project_id") val projectId: String = "",
    @SerialName("key") val key: String = "",
    @SerialName("title") val title: String = "",
    @SerialName("fields_json") val fieldsJson: String = "",
    @SerialName("version") val version: Long = 0L,
    @SerialName("feishu_record_id") val feishuRecordId: String = "",
    @SerialName("sync_state") val syncState: String = "",
    @SerialName("conflicts") val conflicts: List<SyncConflictState> = emptyList(),
    @SerialName("updated_by") val updatedBy: String = "",
    @SerialName("updated_at") val updatedAt: Long = 0L,
    @SerialName("card") val card: BoardCardState? = null,
)

@Serializable
data class DailyLogEntryRecord(
    @SerialName("id") val id: String = "",
    @SerialName("project_id") val projectId: String = "",
    @SerialName("day") val day: String = "",
    @SerialName("kind") val kind: String = "",
    @SerialName("ref") val ref: String = "",
    @SerialName("body") val body: String = "",
    @SerialName("at") val at: Long = 0L,
)

@Serializable
data class RoleGrantRecord(
    @SerialName("member_id") val memberId: String = "",
    @SerialName("role") val role: String = "",
    @SerialName("scope") val scope: String = "",
    @SerialName("granted_by") val grantedBy: String = "",
    @SerialName("granted_at") val grantedAt: Long = 0L,
    @SerialName("expires_at") val expiresAt: Long? = null,
    @SerialName("reason") val reason: String = "",
    @SerialName("grant_id") val grantId: String = "",
)

@Serializable
data class MemberRecord(
    @SerialName("id") val id: String = "",
    @SerialName("name") val name: String = "",
    @SerialName("status") val status: String = "",
    @SerialName("feishu_open_id") val feishuOpenId: String = "",
    @SerialName("feishu_union_id") val feishuUnionId: String = "",
    @SerialName("language") val language: String = "",
    @SerialName("git_name") val gitName: String = "",
    @SerialName("git_email") val gitEmail: String = "",
    @SerialName("github_login") val githubLogin: String = "",
    @SerialName("department_id") val departmentId: String = "",
    @SerialName("department_name") val departmentName: String = "",
    @SerialName("provisioned_by") val provisionedBy: String = "",
    @SerialName("provisioned_at") val provisionedAt: Long? = null,
    @SerialName("deactivated_at") val deactivatedAt: Long? = null,
    @SerialName("deactivated_by") val deactivatedBy: String = "",
    @SerialName("last_sign_in_at") val lastSignInAt: Long? = null,
    @SerialName("roles") val roles: List<RoleGrantRecord> = emptyList(),
    @SerialName("project_ids") val projectIds: List<String> = emptyList(),
    @SerialName("is_owner") val isOwner: Boolean = false,
    @SerialName("version") val version: Long = 0L,
    @SerialName("focus_until") val focusUntil: Long? = null,
)

@Serializable
data class NotificationRecord(
    @SerialName("id") val id: String = "",
    @SerialName("kind") val kind: String = "",
    @SerialName("ref") val ref: String = "",
    @SerialName("state") val state: String = "",
    @SerialName("held_until") val heldUntil: Long? = null,
    @SerialName("at") val at: Long = 0L,
    @SerialName("title_key") val titleKey: String = "",
    @SerialName("params") val params: Map<String, String> = emptyMap(),
    @SerialName("link") val link: String = "",
)

@Serializable
data class SettingRecord(
    @SerialName("key") val key: String = "",
    @SerialName("scope") val scope: String = "",
    @SerialName("value_json") val valueJson: String = "",
    @SerialName("default_json") val defaultJson: String = "",
    @SerialName("is_set") val isSet: Boolean = false,
    @SerialName("version") val version: Long = 0L,
    @SerialName("updated_by") val updatedBy: String = "",
    @SerialName("updated_at") val updatedAt: Long? = null,
    @SerialName("edit_role") val editRole: String = "",
)

@Serializable
data class PrivacyRecord(
    @SerialName("current_version") val currentVersion: Int = 0,
    @SerialName("acked_version") val ackedVersion: Int = 0,
    @SerialName("needs_ack") val needsAck: Boolean = false,
)

@Serializable
data class OwnershipTransferRecord(
    @SerialName("id") val id: String = "",
    @SerialName("from") val from: MemberRefState? = null,
    @SerialName("to") val to: MemberRefState? = null,
    @SerialName("started_at") val startedAt: Long = 0L,
    @SerialName("expires_at") val expiresAt: Long = 0L,
    @SerialName("state") val state: String = "",
    @SerialName("resolved_at") val resolvedAt: Long? = null,
)

@Serializable
data class AlertRoutedRecord(
    @SerialName("alert_id") val alertId: String = "",
    @SerialName("escalation_level") val escalationLevel: Int = 0,
)

@Serializable
data class HubProfileState(
    @SerialName("name") val name: String = "",
    @SerialName("memory_bytes") val memoryBytes: Long = 0L,
    @SerialName("disk_class") val diskClass: String = "",
    @SerialName("forced") val forced: Boolean = false,
    @SerialName("restart_needed") val restartNeeded: Boolean = false,
    @SerialName("display_name") val displayName: String = "",
    @SerialName("display_key") val displayKey: String = "",
    @SerialName("detected") val detected: String = "",
)

@Serializable
data class DegradedReasonState(
    @SerialName("kind") val kind: String = "",
    @SerialName("since") val since: Long = 0L,
    @SerialName("expected_until") val expectedUntil: Long? = null,
    @SerialName("expected_duration_s") val expectedDurationS: Long? = null,
    @SerialName("params") val params: Map<String, String> = emptyMap(),
)

@Serializable
data class MemoryStatusState(
    @SerialName("pressure") val pressure: String = "",
    @SerialName("used_bytes") val usedBytes: Long = 0L,
    @SerialName("total_bytes") val totalBytes: Long = 0L,
    @SerialName("swap_bytes") val swapBytes: Long = 0L,
    @SerialName("compressed_bytes") val compressedBytes: Long = 0L,
    @SerialName("swap_writes_today_bytes") val swapWritesTodayBytes: Long = 0L,
)

@Serializable
data class DiskStatusState(
    @SerialName("used_percent") val usedPercent: Int = 0,
    @SerialName("level") val level: Int = 0,
    @SerialName("free_bytes") val freeBytes: Long = 0L,
)

@Serializable
data class HubQueueStatusState(
    @SerialName("paused") val paused: Boolean = false,
    @SerialName("paused_by") val pausedBy: String = "",
    @SerialName("paused_at") val pausedAt: Long? = null,
    @SerialName("length") val length: Int = 0,
    @SerialName("running_job_id") val runningJobId: String = "",
    @SerialName("running_route") val runningRoute: String = "",
)

@Serializable
data class WindowStatusState(
    @SerialName("enabled") val enabled: Boolean = false,
    @SerialName("effective") val effective: Boolean = false,
    @SerialName("active") val active: Boolean = false,
    @SerialName("manual") val manual: Boolean = false,
    @SerialName("manual_by") val manualBy: String = "",
    @SerialName("manual_at") val manualAt: Long? = null,
    @SerialName("start") val start: String = "",
    @SerialName("end") val end: String = "",
    @SerialName("days") val days: List<String> = emptyList(),
    @SerialName("next_start_at") val nextStartAt: Long? = null,
    @SerialName("next_end_at") val nextEndAt: Long? = null,
    @SerialName("state") val state: String = "",
    @SerialName("heavy_jobs_waiting") val heavyJobsWaiting: Int = 0,
    @SerialName("config_version") val configVersion: Long = 0L,
)

@Serializable
data class UpsStatusState(
    @SerialName("present") val present: Boolean = false,
    @SerialName("on_battery") val onBattery: Boolean = false,
    @SerialName("percent") val percent: Int = 0,
    @SerialName("minutes_left") val minutesLeft: Int = 0,
    @SerialName("state") val state: String = "",
)

@Serializable
data class KillSwitchStatusState(
    @SerialName("on") val on: Boolean = false,
    @SerialName("scope") val scope: String = "",
    @SerialName("include_build_intake") val includeBuildIntake: Boolean = false,
)

@Serializable
data class AlertCountsState(
    @SerialName("open") val open: Int = 0,
    @SerialName("critical") val critical: Int = 0,
    @SerialName("warning") val warning: Int = 0,
    @SerialName("info") val info: Int = 0,
    @SerialName("unacknowledged") val unacknowledged: Int = 0,
)

@Serializable
data class OnDutyPersonState(
    @SerialName("member_id") val memberId: String = "",
    @SerialName("name") val name: String = "",
    @SerialName("until") val until: Long = 0L,
)

@Serializable
data class OnDutyNowState(
    @SerialName("primary") val primary: OnDutyPersonState? = null,
    @SerialName("backup") val backup: OnDutyPersonState? = null,
    @SerialName("roster_configured") val rosterConfigured: Boolean = false,
)

@Serializable
data class HubStatusState(
    @SerialName("sent_at") val sentAt: Long = 0L,
    @SerialName("degraded") val degraded: List<DegradedReasonState> = emptyList(),
    @SerialName("affects_me") val affectsMe: List<String> = emptyList(),
    @SerialName("memory") val memory: MemoryStatusState? = null,
    @SerialName("disk") val disk: DiskStatusState? = null,
    @SerialName("queue") val queue: HubQueueStatusState? = null,
    @SerialName("profile") val profile: HubProfileState? = null,
    @SerialName("window") val window: WindowStatusState? = null,
    @SerialName("ups") val ups: UpsStatusState? = null,
    @SerialName("kill_switch") val killSwitch: KillSwitchStatusState? = null,
    @SerialName("recovering") val recovering: Boolean = false,
    @SerialName("alerts") val alerts: AlertCountsState? = null,
    @SerialName("on_duty") val onDuty: OnDutyNowState? = null,
)

@Serializable
data class HeaderIndicatorState(
    @SerialName("visible") val visible: Boolean = false,
    @SerialName("primary_kind") val primaryKind: String = "",
    @SerialName("extra_count") val extraCount: Int = 0,
    @SerialName("affects_me") val affectsMe: List<String> = emptyList(),
)

@Serializable
data class AlertRecord(
    @SerialName("id") val id: String = "",
    @SerialName("kind") val kind: String = "",
    @SerialName("severity") val severity: String = "",
    @SerialName("state") val state: String = "",
    @SerialName("source") val source: String = "",
    @SerialName("subject_ref") val subjectRef: String = "",
    @SerialName("title_key") val titleKey: String = "",
    @SerialName("params") val params: Map<String, String> = emptyMap(),
    @SerialName("created_at") val createdAt: Long = 0L,
    @SerialName("last_seen_at") val lastSeenAt: Long = 0L,
    @SerialName("count") val count: Int = 0,
    @SerialName("routed_to") val routedTo: MemberRefState? = null,
    @SerialName("escalation_level") val escalationLevel: Int = 0,
    @SerialName("assigned_to") val assignedTo: MemberRefState? = null,
    @SerialName("acked_by") val ackedBy: MemberRefState? = null,
    @SerialName("acked_at") val ackedAt: Long? = null,
    @SerialName("resolved_by") val resolvedBy: MemberRefState? = null,
    @SerialName("resolved_at") val resolvedAt: Long? = null,
    @SerialName("note") val note: String = "",
    @SerialName("dedupe_key") val dedupeKey: String = "",
)

@Serializable
data class NodeResourcesState(
    @SerialName("cpu_cores") val cpuCores: Int = 0,
    @SerialName("mem_bytes") val memBytes: Long = 0L,
    @SerialName("disk_free_bytes") val diskFreeBytes: Long = 0L,
    @SerialName("disk_total_bytes") val diskTotalBytes: Long = 0L,
    @SerialName("load1") val load1: Double = 0.0,
    @SerialName("node_time_ms") val nodeTimeMs: Long = 0L,
)

@Serializable
data class NodeCheckState(
    @SerialName("key") val key: String = "",
    @SerialName("state") val state: String = "",
    @SerialName("detail_key") val detailKey: String = "",
    @SerialName("args") val args: Map<String, String> = emptyMap(),
    @SerialName("at") val at: Long = 0L,
)

@Serializable
data class BuildNodeRecord(
    @SerialName("id") val id: String = "",
    @SerialName("name") val name: String = "",
    @SerialName("os") val os: String = "",
    @SerialName("arch") val arch: String = "",
    @SerialName("owner") val owner: MemberRefState? = null,
    @SerialName("state") val state: String = "",
    @SerialName("capabilities") val capabilities: List<String> = emptyList(),
    @SerialName("labels") val labels: List<String> = emptyList(),
    @SerialName("pinned_kinds") val pinnedKinds: List<String> = emptyList(),
    @SerialName("trusted_signing") val trustedSigning: Boolean = false,
    @SerialName("overflow") val overflow: Boolean = false,
    @SerialName("enabled") val enabled: Boolean = false,
    @SerialName("resources") val resources: NodeResourcesState? = null,
    @SerialName("last_seen_at") val lastSeenAt: Long? = null,
    @SerialName("version") val version: String = "",
    @SerialName("cert_not_after") val certNotAfter: Long? = null,
    @SerialName("running_job_id") val runningJobId: String = "",
    @SerialName("checks") val checks: List<NodeCheckState> = emptyList(),
    @SerialName("setup_step") val setupStep: Int? = null,
    @SerialName("clock_skew_ms") val clockSkewMs: Long? = null,
    @SerialName("health") val health: List<String> = emptyList(),
    @SerialName("registered_by") val registeredBy: String = "",
    @SerialName("created_at") val createdAt: Long = 0L,
    @SerialName("version_row") val versionRow: Long = 0L,
)

@Serializable
data class TwoPersonRequestRecord(
    @SerialName("id") val id: String = "",
    @SerialName("action") val action: String = "",
    @SerialName("target") val target: String = "",
    @SerialName("summary") val summary: String = "",
    @SerialName("initiator") val initiator: MemberRefState? = null,
    @SerialName("initiated_at") val initiatedAt: Long = 0L,
    @SerialName("expires_at") val expiresAt: Long = 0L,
    @SerialName("needs_super_admin") val needsSuperAdmin: Boolean = false,
    @SerialName("state") val state: String = "",
    @SerialName("second") val second: MemberRefState? = null,
    @SerialName("second_at") val secondAt: Long? = null,
    @SerialName("solo_due_at") val soloDueAt: Long? = null,
    @SerialName("result") val result: String = "",
)

@Serializable
data class HubGuardState(
    @SerialName("guard") val guard: String = "",
    @SerialName("level") val level: String = "",
    @SerialName("detail") val detail: String = "",
)

@Serializable
data class MissedJobRefState(
    @SerialName("job") val job: String = "",
    @SerialName("due_at") val dueAt: Long = 0L,
    @SerialName("reason") val reason: String = "",
)

@Serializable
data class HandoverItemRecord(
    @SerialName("id") val id: String = "",
    @SerialName("handover_id") val handoverId: String = "",
    @SerialName("kind") val kind: String = "",
    @SerialName("ref") val ref: String = "",
    @SerialName("summary") val summary: String = "",
    @SerialName("suggested_to") val suggestedTo: MemberRefState? = null,
    @SerialName("state") val state: String = "",
    @SerialName("resolved_to") val resolvedTo: MemberRefState? = null,
    @SerialName("resolved_by") val resolvedBy: String = "",
    @SerialName("resolved_at") val resolvedAt: Long? = null,
    @SerialName("note") val note: String = "",
)

@Serializable
data class HandoverRecord(
    @SerialName("handover_id") val handoverId: String = "",
    @SerialName("member_id") val memberId: String = "",
    @SerialName("open_items") val openItems: Int = 0,
    @SerialName("completed") val completed: Boolean = false,
    @SerialName("items") val items: List<HandoverItemRecord> = emptyList(),
)

@Serializable
data class ExclusiveWindowSettingState(
    @SerialName("enabled") val enabled: Boolean = false,
    @SerialName("start") val start: String = "",
    @SerialName("end") val end: String = "",
    @SerialName("days") val days: List<String> = emptyList(),
    @SerialName("tz") val tz: String = "",
)

@Serializable
data class WindowChangedRecord(
    @SerialName("setting") val setting: ExclusiveWindowSettingState? = null,
    @SerialName("version") val version: Long = 0L,
    @SerialName("by") val by: String = "",
    @SerialName("derived_times") val derivedTimes: Map<String, String> = emptyMap(),
)

@Serializable
data class TestCheckState(
    @SerialName("key") val key: String = "",
    @SerialName("state") val state: String = "",
    @SerialName("error_text") val errorText: String = "",
    @SerialName("duration_ms") val durationMs: Long = 0L,
    @SerialName("facts") val facts: Map<String, String> = emptyMap(),
)

@Serializable
data class TestResultState(
    @SerialName("test_id") val testId: String = "",
    @SerialName("state") val state: String = "",
    @SerialName("checks") val checks: List<TestCheckState> = emptyList(),
    @SerialName("started_at") val startedAt: Long = 0L,
    @SerialName("ended_at") val endedAt: Long? = null,
    @SerialName("summary") val summary: String = "",
)

@Serializable
data class TestRecord(
    @SerialName("test_id") val testId: String = "",
    @SerialName("kind") val kind: String = "",
    @SerialName("subject_id") val subjectId: String = "",
    @SerialName("result") val result: TestResultState? = null,
)

@Serializable
data class BackupTargetRecord(
    @SerialName("id") val id: String = "",
    @SerialName("name") val name: String = "",
    @SerialName("kind") val kind: String = "",
    @SerialName("secret_set") val secretSet: Boolean = false,
    @SerialName("extra_recipients") val extraRecipients: List<String> = emptyList(),
    @SerialName("enabled") val enabled: Boolean = false,
    @SerialName("last_test") val lastTest: TestResultState? = null,
    @SerialName("last_backup_at") val lastBackupAt: Long? = null,
    @SerialName("last_restore_test") val lastRestoreTest: TestResultState? = null,
    @SerialName("version") val version: Long = 0L,
)

@Serializable
data class StorageStatusRecord(
    @SerialName("archive_status") val archiveStatus: String = "",
    @SerialName("last_push_at") val lastPushAt: Long? = null,
    @SerialName("lag_seconds") val lagSeconds: Long? = null,
    @SerialName("targets") val targets: List<BackupTargetRecord> = emptyList(),
)

@Serializable
data class CloudRunnerRecord(
    @SerialName("id") val id: String = "",
    @SerialName("name") val name: String = "",
    @SerialName("provider") val provider: String = "",
    @SerialName("repository") val repository: String = "",
    @SerialName("labels") val labels: List<String> = emptyList(),
    @SerialName("secret_set") val secretSet: Boolean = false,
    @SerialName("cost_per_minute_note") val costPerMinuteNote: String = "",
    @SerialName("spend_cap_micro") val spendCapMicro: Long? = null,
    @SerialName("spend_month_micro") val spendMonthMicro: Long = 0L,
    @SerialName("enabled") val enabled: Boolean = false,
    @SerialName("last_test") val lastTest: TestResultState? = null,
    @SerialName("version") val version: Long = 0L,
)

@Serializable
data class SettingChangedRecord(
    @SerialName("key") val key: String = "",
    @SerialName("scope") val scope: String = "",
    @SerialName("old_json") val oldJson: String = "",
    @SerialName("new_json") val newJson: String = "",
    @SerialName("version") val version: Long = 0L,
    @SerialName("by") val by: String = "",
)

@Serializable
data class PrivacyAckRecord(
    @SerialName("member_id") val memberId: String = "",
    @SerialName("version") val version: Int = 0,
    @SerialName("client") val client: String = "",
    @SerialName("device_id") val deviceId: String = "",
)

@Serializable
data class WindowsSigningConfigState(
    @SerialName("pfx_devinfo_path") val pfxDevinfoPath: String = "",
    @SerialName("thumbprint") val thumbprint: String = "",
    @SerialName("timestamp_url") val timestampUrl: String = "",
    @SerialName("external_endpoint") val externalEndpoint: String = "",
    @SerialName("external_secret_ref") val externalSecretRef: String = "",
)

@Serializable
data class WindowsSigningProviderRecord(
    @SerialName("provider") val provider: String = "",
    @SerialName("label_key") val labelKey: String = "",
    @SerialName("publisher_subject") val publisherSubject: String = "",
    @SerialName("cert_expires_at") val certExpiresAt: Long? = null,
    @SerialName("last_test") val lastTest: TestResultState? = null,
    @SerialName("config") val config: WindowsSigningConfigState? = null,
    @SerialName("version") val version: Long = 0L,
)

@Serializable
data class DeveloperAccountRecord(
    @SerialName("id") val id: String = "",
    @SerialName("platform") val platform: String = "",
    @SerialName("account_key") val accountKey: String = "",
    @SerialName("status") val status: String = "",
    @SerialName("last_check") val lastCheck: TestResultState? = null,
    @SerialName("confirmed_by") val confirmedBy: MemberRefState? = null,
    @SerialName("confirmed_at") val confirmedAt: Long? = null,
    @SerialName("version") val version: Long = 0L,
)

@Serializable
data class TeamMirrorState(
    @SerialName("enabled") val enabled: Boolean = false,
    @SerialName("org") val org: String = "",
    @SerialName("team") val team: String = "",
)

@Serializable
data class DevinfoRemoteRecord(
    @SerialName("url") val url: String = "",
    @SerialName("auth_kind") val authKind: String = "",
    @SerialName("secret_set") val secretSet: Boolean = false,
    @SerialName("ssh_public_key") val sshPublicKey: String = "",
    @SerialName("host_key_fingerprint") val hostKeyFingerprint: String = "",
    @SerialName("team_mirror") val teamMirror: TeamMirrorState? = null,
    @SerialName("drift_lines") val driftLines: List<String> = emptyList(),
    @SerialName("drift_reported_at") val driftReportedAt: Long? = null,
    @SerialName("last_test") val lastTest: TestResultState? = null,
    @SerialName("version") val version: Long = 0L,
)

@Serializable
data class ChecklistLinkState(
    @SerialName("title_key") val titleKey: String = "",
    @SerialName("url") val url: String = "",
)

@Serializable
data class ChecklistStepRecord(
    @SerialName("run_id") val runId: String = "",
    @SerialName("index") val index: Int = 0,
    @SerialName("key") val key: String = "",
    @SerialName("status") val status: String = "",
    @SerialName("description_key") val descriptionKey: String = "",
    @SerialName("links") val links: List<ChecklistLinkState> = emptyList(),
    @SerialName("command") val command: String = "",
    @SerialName("detail") val detail: String = "",
    @SerialName("auto_detected") val autoDetected: Boolean = false,
    @SerialName("required") val required: Boolean = false,
    @SerialName("updated_at") val updatedAt: Long? = null,
)

@Serializable
data class ChecklistRunRecord(
    @SerialName("id") val id: String = "",
    @SerialName("kind") val kind: String = "",
    @SerialName("subject") val subject: String = "",
    @SerialName("started_by") val startedBy: MemberRefState? = null,
    @SerialName("started_at") val startedAt: Long = 0L,
    @SerialName("status") val status: String = "",
    @SerialName("ended_at") val endedAt: Long? = null,
    @SerialName("steps") val steps: List<ChecklistStepRecord> = emptyList(),
)

@Serializable
data class DevinfoPinRecord(
    @SerialName("commit_sha") val commitSha: String = "",
    @SerialName("pinned_by") val pinnedBy: MemberRefState? = null,
    @SerialName("pinned_at") val pinnedAt: Long = 0L,
    @SerialName("verify_job_id") val verifyJobId: String = "",
)

@Serializable
data class CredentialExpiryRecord(
    @SerialName("id") val id: String = "",
    @SerialName("kind") val kind: String = "",
    @SerialName("path") val path: String = "",
    @SerialName("app_key") val appKey: String = "",
    @SerialName("platform") val platform: String = "",
    @SerialName("expires_at") val expiresAt: Long? = null,
    @SerialName("level") val level: String = "",
)

@Serializable
data class SigningEventRecord(
    @SerialName("id") val id: String = "",
    @SerialName("job_id") val jobId: String = "",
    @SerialName("initiator") val initiator: MemberRefState? = null,
    @SerialName("commit_sha") val commitSha: String = "",
    @SerialName("files") val files: List<String> = emptyList(),
    @SerialName("purpose") val purpose: String = "",
    @SerialName("result") val result: String = "",
    @SerialName("at") val at: Long = 0L,
)

@Serializable
data class WallLineState(
    @SerialName("sender_name") val senderName: String = "",
    @SerialName("text") val text: String = "",
    @SerialName("at") val at: Long = 0L,
    @SerialName("is_agent") val isAgent: Boolean = false,
)

@Serializable
data class WallThreadState(
    @SerialName("thread_id") val threadId: String = "",
    @SerialName("project_id") val projectId: String = "",
    @SerialName("title") val title: String = "",
    @SerialName("status") val status: String = "",
    @SerialName("active_member_names") val activeMemberNames: List<String> = emptyList(),
    @SerialName("recent") val recent: List<WallLineState> = emptyList(),
    @SerialName("updated_at") val updatedAt: Long = 0L,
)

@Serializable
data class WallQueueState(
    @SerialName("length") val length: Int = 0,
    @SerialName("running_job_id") val runningJobId: String = "",
    @SerialName("running_title") val runningTitle: String = "",
    @SerialName("running_route_label") val runningRouteLabel: String = "",
    @SerialName("log_tail") val logTail: List<String> = emptyList(),
    @SerialName("heavy_window_start") val heavyWindowStart: String = "",
    @SerialName("heavy_window_end") val heavyWindowEnd: String = "",
    @SerialName("heavy_window_active") val heavyWindowActive: Boolean = false,
    @SerialName("run_now_by_name") val runNowByName: String = "",
    @SerialName("run_now_at") val runNowAt: Long? = null,
)

@Serializable
data class WallProjectState(
    @SerialName("project_id") val projectId: String = "",
    @SerialName("name") val name: String = "",
    @SerialName("stage") val stage: String = "",
    @SerialName("open_threads") val openThreads: Int = 0,
    @SerialName("running_turns") val runningTurns: Int = 0,
)

// ---------- Top-level Topic States (9 topics) ----------

@Serializable
data class ThreadState(
    @SerialName("topic") override val topic: String = "",
    @SerialName("last_seq") override val lastSeq: Long = 0L,
    @SerialName("has_snapshot") override val hasSnapshot: Boolean = false,
    @SerialName("needs_resync") override val needsResync: Boolean = false,
    @SerialName("resync_reason") override val resyncReason: String = "",
    @SerialName("resync_from_seq") override val resyncFromSeq: Long = 0L,
    @SerialName("last_outcome") override val lastOutcome: String = ReduceOutcome.NONE,
    @SerialName("thread") val thread: ThreadRecord? = null,
    @SerialName("messages") val messages: List<MessageRecord> = emptyList(),
    @SerialName("running_turn") val runningTurn: TurnRecord? = null,
    @SerialName("last_turn") val lastTurn: TurnRecord? = null,
    @SerialName("queued") val queued: List<MessageRecord> = emptyList(),
    @SerialName("waiting") val waiting: TurnWaitingState? = null,
    @SerialName("streaming_items") val streamingItems: List<StreamingTextState> = emptyList(),
    @SerialName("plan") val plan: List<PlanStepState> = emptyList(),
    @SerialName("tools") val tools: List<AgentToolState> = emptyList(),
    @SerialName("files_changed") val filesChanged: List<AgentFileChangeState> = emptyList(),
    @SerialName("pending_question") val pendingQuestion: AgentQuestionState? = null,
    @SerialName("approvals") val approvals: List<ApprovalState> = emptyList(),
    @SerialName("locks") val locks: List<LockState> = emptyList(),
    @SerialName("catch_up") val catchUp: CatchUpCardState? = null,
    @SerialName("side_effects") val sideEffects: List<SideEffectRecord> = emptyList(),
    @SerialName("jobs") val jobs: List<BuildJobRecord> = emptyList(),
    @SerialName("signoffs") val signoffs: List<SignOffRequestRecord> = emptyList(),
    @SerialName("decisions") val decisions: List<DecisionRecord> = emptyList(),
    @SerialName("interrupted") val interrupted: InterruptedState? = null,
    @SerialName("presence") val presence: List<MemberPresenceState> = emptyList(),
    @SerialName("typing_member_ids") val typingMemberIds: List<String> = emptyList(),
) : TopicState

@Serializable
data class ProjectState(
    @SerialName("topic") override val topic: String = "",
    @SerialName("last_seq") override val lastSeq: Long = 0L,
    @SerialName("has_snapshot") override val hasSnapshot: Boolean = false,
    @SerialName("needs_resync") override val needsResync: Boolean = false,
    @SerialName("resync_reason") override val resyncReason: String = "",
    @SerialName("resync_from_seq") override val resyncFromSeq: Long = 0L,
    @SerialName("last_outcome") override val lastOutcome: String = ReduceOutcome.NONE,
    @SerialName("project") val project: ProjectRecord? = null,
    @SerialName("threads") val threads: List<ThreadRecord> = emptyList(),
    @SerialName("backlog") val backlog: List<BacklogItemRecord> = emptyList(),
    @SerialName("daily_log") val dailyLog: List<DailyLogEntryRecord> = emptyList(),
    @SerialName("metadata_only") val metadataOnly: Boolean = false,
) : TopicState

@Serializable
data class MeState(
    @SerialName("topic") override val topic: String = StreamTopic.ME,
    @SerialName("last_seq") override val lastSeq: Long = 0L,
    @SerialName("has_snapshot") override val hasSnapshot: Boolean = false,
    @SerialName("needs_resync") override val needsResync: Boolean = false,
    @SerialName("resync_reason") override val resyncReason: String = "",
    @SerialName("resync_from_seq") override val resyncFromSeq: Long = 0L,
    @SerialName("last_outcome") override val lastOutcome: String = ReduceOutcome.NONE,
    @SerialName("member") val member: MemberRecord? = null,
    @SerialName("notifications") val notifications: List<NotificationRecord> = emptyList(),
    @SerialName("unread") val unread: Int = 0,
    @SerialName("my_jobs") val myJobs: List<BuildJobRecord> = emptyList(),
    @SerialName("my_threads") val myThreads: List<ThreadRecord> = emptyList(),
    @SerialName("settings") val settings: List<SettingRecord> = emptyList(),
    @SerialName("privacy") val privacy: PrivacyRecord? = null,
    @SerialName("signoff_cards") val signoffCards: List<SignOffRequestRecord> = emptyList(),
    @SerialName("pending_transfer") val pendingTransfer: OwnershipTransferRecord? = null,
    @SerialName("feature_flags") val featureFlags: Map<String, Boolean> = emptyMap(),
    @SerialName("routed_alerts") val routedAlerts: List<AlertRoutedRecord> = emptyList(),
    @SerialName("diagnostics_count") val diagnosticsCount: Int = 0,
    @SerialName("needs_member_refresh") val needsMemberRefresh: Boolean = false,
) : TopicState

@Serializable
data class BuildqState(
    @SerialName("topic") override val topic: String = StreamTopic.BUILDQ,
    @SerialName("last_seq") override val lastSeq: Long = 0L,
    @SerialName("has_snapshot") override val hasSnapshot: Boolean = false,
    @SerialName("needs_resync") override val needsResync: Boolean = false,
    @SerialName("resync_reason") override val resyncReason: String = "",
    @SerialName("resync_from_seq") override val resyncFromSeq: Long = 0L,
    @SerialName("last_outcome") override val lastOutcome: String = ReduceOutcome.NONE,
    @SerialName("jobs") val jobs: List<BuildJobRecord> = emptyList(),
    @SerialName("status") val status: QueueStatusState? = null,
) : TopicState

@Serializable
data class JobState(
    @SerialName("topic") override val topic: String = "",
    @SerialName("last_seq") override val lastSeq: Long = 0L,
    @SerialName("has_snapshot") override val hasSnapshot: Boolean = false,
    @SerialName("needs_resync") override val needsResync: Boolean = false,
    @SerialName("resync_reason") override val resyncReason: String = "",
    @SerialName("resync_from_seq") override val resyncFromSeq: Long = 0L,
    @SerialName("last_outcome") override val lastOutcome: String = ReduceOutcome.NONE,
    @SerialName("job") val job: BuildJobRecord? = null,
    @SerialName("log_tail_base64") val logTailBase64: String = "",
    @SerialName("log_offset") val logOffset: Long = 0L,
    @SerialName("log_next_offset") val logNextOffset: Long = 0L,
) : TopicState

@Serializable
data class HubState(
    @SerialName("topic") override val topic: String = StreamTopic.HUB,
    @SerialName("last_seq") override val lastSeq: Long = 0L,
    @SerialName("has_snapshot") override val hasSnapshot: Boolean = false,
    @SerialName("needs_resync") override val needsResync: Boolean = false,
    @SerialName("resync_reason") override val resyncReason: String = "",
    @SerialName("resync_from_seq") override val resyncFromSeq: Long = 0L,
    @SerialName("last_outcome") override val lastOutcome: String = ReduceOutcome.NONE,
    @SerialName("status") val status: HubStatusState? = null,
    @SerialName("header_indicator") val headerIndicator: HeaderIndicatorState = HeaderIndicatorState(),
    @SerialName("open_alerts") val openAlerts: List<AlertRecord> = emptyList(),
    @SerialName("on_duty") val onDuty: OnDutyNowState? = null,
    @SerialName("nodes") val nodes: List<BuildNodeRecord> = emptyList(),
    @SerialName("nodes_count") val nodesCount: Int = 0,
    @SerialName("pending_two_person") val pendingTwoPerson: List<TwoPersonRequestRecord> = emptyList(),
    @SerialName("guards") val guards: Map<String, HubGuardState> = emptyMap(),
    @SerialName("missed_schedules") val missedSchedules: List<MissedJobRefState> = emptyList(),
    @SerialName("members") val members: List<MemberRecord> = emptyList(),
    @SerialName("roles") val roles: List<RoleGrantRecord> = emptyList(),
    @SerialName("ownership_transfer") val ownershipTransfer: OwnershipTransferRecord? = null,
    @SerialName("handovers") val handovers: List<HandoverRecord> = emptyList(),
    @SerialName("window_setting") val windowSetting: WindowChangedRecord? = null,
    @SerialName("storage") val storage: StorageStatusRecord? = null,
    @SerialName("tests") val tests: List<TestRecord> = emptyList(),
    @SerialName("cloud_runners") val cloudRunners: List<CloudRunnerRecord> = emptyList(),
    @SerialName("settings") val settings: List<SettingChangedRecord> = emptyList(),
    @SerialName("client_errors_count") val clientErrorsCount: Int = 0,
    @SerialName("recent_privacy_acks") val recentPrivacyAcks: List<PrivacyAckRecord> = emptyList(),
    @SerialName("windows_signing_provider") val windowsSigningProvider: WindowsSigningProviderRecord? = null,
    @SerialName("developer_accounts") val developerAccounts: List<DeveloperAccountRecord> = emptyList(),
    @SerialName("devinfo_remote") val devinfoRemote: DevinfoRemoteRecord? = null,
    @SerialName("checklists") val checklists: List<ChecklistRunRecord> = emptyList(),
) : TopicState

@Serializable
data class TeamState(
    @SerialName("topic") override val topic: String = StreamTopic.TEAM,
    @SerialName("last_seq") override val lastSeq: Long = 0L,
    @SerialName("has_snapshot") override val hasSnapshot: Boolean = false,
    @SerialName("needs_resync") override val needsResync: Boolean = false,
    @SerialName("resync_reason") override val resyncReason: String = "",
    @SerialName("resync_from_seq") override val resyncFromSeq: Long = 0L,
    @SerialName("last_outcome") override val lastOutcome: String = ReduceOutcome.NONE,
    @SerialName("date") val date: String = "",
    @SerialName("member_ids") val memberIds: List<String> = emptyList(),
    @SerialName("active_now") val activeNow: Int = 0,
    @SerialName("turns_today") val turnsToday: Int = 0,
    @SerialName("jobs_today") val jobsToday: Int = 0,
    @SerialName("needs_refresh") val needsRefresh: Boolean = false,
) : TopicState

@Serializable
data class WallState(
    @SerialName("topic") override val topic: String = StreamTopic.WALL,
    @SerialName("last_seq") override val lastSeq: Long = 0L,
    @SerialName("has_snapshot") override val hasSnapshot: Boolean = false,
    @SerialName("needs_resync") override val needsResync: Boolean = false,
    @SerialName("resync_reason") override val resyncReason: String = "",
    @SerialName("resync_from_seq") override val resyncFromSeq: Long = 0L,
    @SerialName("last_outcome") override val lastOutcome: String = ReduceOutcome.NONE,
    @SerialName("mode") val mode: String = "",
    @SerialName("scope") val scope: String = "",
    @SerialName("threads") val threads: List<WallThreadState> = emptyList(),
    @SerialName("queue") val queue: WallQueueState? = null,
    @SerialName("projects") val projects: List<WallProjectState> = emptyList(),
    @SerialName("generated_at") val generatedAt: Long = 0L,
    @SerialName("language") val language: String = "",
) : TopicState

@Serializable
data class SigningState(
    @SerialName("topic") override val topic: String = StreamTopic.SIGNING,
    @SerialName("last_seq") override val lastSeq: Long = 0L,
    @SerialName("has_snapshot") override val hasSnapshot: Boolean = false,
    @SerialName("needs_resync") override val needsResync: Boolean = false,
    @SerialName("resync_reason") override val resyncReason: String = "",
    @SerialName("resync_from_seq") override val resyncFromSeq: Long = 0L,
    @SerialName("last_outcome") override val lastOutcome: String = ReduceOutcome.NONE,
    @SerialName("pin") val pin: DevinfoPinRecord? = null,
    @SerialName("expiries") val expiries: List<CredentialExpiryRecord> = emptyList(),
    @SerialName("recent_events") val recentEvents: List<SigningEventRecord> = emptyList(),
) : TopicState

/**
 * Deterministic canonical JSON encoding with explicit nulls, defaults, and recursively sorted keys
 * for cross-platform conformance assertions against contracts/conformance JSON fixtures (ADR 0055).
 */
object CanonicalJson {
    @OptIn(ExperimentalSerializationApi::class)
    val json: Json = Json {
        encodeDefaults = true
        explicitNulls = true
        ignoreUnknownKeys = true
    }

    fun normalize(element: JsonElement): JsonElement = when (element) {
        is JsonObject -> JsonObject(
            element.entries
                .sortedBy { it.key }
                .associate { (k, v) -> k to normalize(v) },
        )
        is JsonArray -> JsonArray(element.map { normalize(it) })
        else -> element
    }

    fun normalizeString(rawJson: String): String =
        json.encodeToString(JsonElement.serializer(), normalize(json.parseToJsonElement(rawJson)))

    fun encodeTopicState(state: TopicState): String {
        val el = when (state) {
            is ThreadState -> json.encodeToJsonElement(state)
            is ProjectState -> json.encodeToJsonElement(state)
            is MeState -> json.encodeToJsonElement(state)
            is BuildqState -> json.encodeToJsonElement(state)
            is JobState -> json.encodeToJsonElement(state)
            is HubState -> json.encodeToJsonElement(state)
            is TeamState -> json.encodeToJsonElement(state)
            is WallState -> json.encodeToJsonElement(state)
            is SigningState -> json.encodeToJsonElement(state)
            else -> error("Unsupported TopicState: ${state::class}")
        }
        return json.encodeToString(JsonElement.serializer(), normalize(el))
    }
}
