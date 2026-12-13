// Canonical TypeScript reducer state types and proto conversion helpers matching
// `backend/internal/stream/reducers/types.go` and `contracts/conformance/schema.json` (ADR 0055).

import type { DescEnum } from '@bufbuild/protobuf';
import {
  JobKindSchema,
  JobPrioritySchema,
  JobState,
  JobStateSchema,
  ResourceClassSchema,
  RouteKindSchema,
  type Artifact,
  type BuildJob,
  type ManualWindow,
  type QueueStatus,
  type Route,
  type SignedWith
} from '$lib/gen/guildhall/v1/build_pb';
import {
  CheckStateSchema,
  RoleSchema,
  TestStateSchema,
  type BlobRef,
  type MemberRef,
  type TestResult
} from '$lib/gen/guildhall/v1/common_pb';
import {
  MemberStatusSchema,
  OwnershipTransferStateSchema,
  type Member,
  type OwnershipTransfer,
  type RoleGrant
} from '$lib/gen/guildhall/v1/members_pb';
import { TurnStateSchema, type Turn } from '$lib/gen/guildhall/v1/run_pb';
import type { BuildJobPayload, BuildJobRouted } from '$lib/gen/guildhall/v1/stream_pb';
import {
  MessageKindSchema,
  MessageModeSchema,
  MessageStateSchema,
  SignOffStateSchema,
  ThreadStatusSchema,
  ThreadVisibilitySchema,
  type Attachment,
  type Message,
  type Reaction,
  type SignOffRequest,
  type Thread
} from '$lib/gen/guildhall/v1/thread_pb';

export type TopicKind =
  | 'thread'
  | 'project'
  | 'me'
  | 'buildq'
  | 'job'
  | 'hub'
  | 'team'
  | 'wall'
  | 'signing';

export const ALL_TOPIC_KINDS: readonly TopicKind[] = [
  'thread',
  'project',
  'me',
  'buildq',
  'job',
  'hub',
  'team',
  'wall',
  'signing'
] as const;

export function topicKindOf(topic: string): TopicKind | null {
  if (topic.startsWith('thread:') && topic.length > 'thread:'.length) return 'thread';
  if (topic.startsWith('project:') && topic.length > 'project:'.length) return 'project';
  if (topic === 'me') return 'me';
  if (topic === 'buildq') return 'buildq';
  if (topic.startsWith('job:') && topic.length > 'job:'.length) return 'job';
  if (topic === 'hub') return 'hub';
  if (topic === 'team') return 'team';
  if (topic === 'wall') return 'wall';
  if (topic === 'signing') return 'signing';
  return null;
}

export type Outcome =
  | ''
  | 'snapshot'
  | 'applied'
  | 'duplicate'
  | 'gap'
  | 'resync'
  | 'awaiting_resync'
  | 'unknown_event'
  | 'ephemeral'
  | 'hub_status'
  | 'ignored'
  | 'ignored_topic';

export interface BaseState {
  topic: string;
  last_seq: number;
  has_snapshot: boolean;
  needs_resync: boolean;
  resync_reason: string;
  resync_from_seq: number;
  last_outcome: Outcome;
}

export interface MemberRefState {
  member_id: string;
  name: string;
}

export interface BlobRefState {
  sha256: string;
  size_bytes: number;
  content_type: string;
  name: string;
}

export interface AttachmentState {
  blob: BlobRefState | null;
  preview_sha256: string;
}

export interface ReactionState {
  emoji: string;
  member_ids: string[];
}

export interface MessageRecord {
  id: string;
  thread_id: string;
  seq: number;
  sender_id: string;
  client_msg_id: string;
  kind: string;
  mode: string;
  state: string;
  text: string;
  attachments: AttachmentState[];
  turn_id: string;
  created_at: number;
  reactions: ReactionState[];
  reply_to_id: string;
}

export interface ThreadRecord {
  id: string;
  project_id: string;
  visibility: string;
  creator_id: string;
  title: string;
  status: string;
  backend_override: string;
  repository_id: string;
  branch: string;
  parent_thread_id: string;
  parent_seq: number;
  budget_cap_micro: number | null;
  last_seq: number;
  created_at: number;
  updated_at: number;
  queued_messages: number;
  waiting_reason: string;
  unread: number;
}

export interface TurnRecord {
  id: string;
  thread_id: string;
  initiator_id: string;
  cosender_ids: string[];
  state: string;
  backend: string;
  profile: string;
  model: string;
  effort: string;
  started_at: number | null;
  ended_at: number | null;
  tokens_in: number;
  tokens_out: number;
  cost_micro: number;
  end_reason: string;
  merged_message_seqs: number[];
}

export interface TurnWaitingDetailState {
  window_end_at: number | null;
  window_start_at: number | null;
  eta_at: number | null;
  expected_duration_s: number | null;
  n_ahead: number | null;
  started_by_name: string;
  action_key: string;
  lock_resource: string;
  job_id: string;
}

export interface TurnWaitingState {
  turn_id: string;
  reason: string;
  detail: TurnWaitingDetailState | null;
}

export interface StreamingTextState {
  turn_id: string;
  item_id: string;
  kind: string;
  text: string;
}

export interface PlanStepState {
  title: string;
  state: string;
}

export interface AgentToolState {
  turn_id: string;
  call_id: string;
  tool: string;
  title: string;
  input_summary: string;
  output_summary: string;
  state: string;
  exit_code: number | null;
  terminal_output_base64: string;
}

export interface AgentFileChangeState {
  turn_id: string;
  path: string;
  change: string;
  additions: number;
  deletions: number;
}

export interface AgentQuestionState {
  turn_id: string;
  question: string;
  options: string[];
}

export interface ApprovalState {
  approval_id: string;
  category: string;
  state: string;
  feishu_instance: string;
  deadline: number | null;
  summary: string;
}

export interface LockState {
  resource: string;
  state: string;
  holder_turn_id: string;
  fencing_token: number;
  waiting_turn_id: string;
}

export interface SideEffectRecord {
  id: string;
  origin_kind: string;
  origin_id: string;
  thread_id: string;
  initiator_id: string;
  kind: string;
  target: string;
  state: string;
  attempts: number;
  result: string;
  created_at: number;
  updated_at: number;
  resolved_by: string;
  resolution: string;
}

export interface CatchUpCardState {
  thread_id: string;
  text: string;
  updated_at: number;
  updated_by: string;
  version: number;
  covers_up_to_seq: number;
}

export interface DecisionRecord {
  id: string;
  thread_id: string;
  message_id: string;
  what: string;
  why: string;
  who: string;
  at: number;
}

export interface InterruptedState {
  confirmed: string[];
  uncertain: string[];
}

export interface MemberPresenceState {
  member_id: string;
  state: string;
}

export interface RouteState {
  kind: string;
  node_id: string;
  node_name: string;
  cloud_runner_id: string;
  cloud_runner_name: string;
  label: string;
  reason_key: string;
}

export interface SignedWithState {
  app_key: string;
  method: string;
  devinfo_commit: string;
  label: string;
}

export interface ManualWindowState {
  by: string;
  by_name: string;
  at: number;
}

export interface ArtifactState {
  name: string;
  sha256: string;
  size_bytes: number;
  retention_class: string;
}

export interface BuildJobRecord {
  id: string;
  kind: string;
  project_id: string;
  thread_id: string;
  turn_id: string;
  initiator_id: string;
  priority: string;
  state: string;
  enqueued_at: number;
  started_at: number | null;
  ended_at: number | null;
  cmd: string;
  cwd_rel: string;
  src_commit: string;
  timeout_s: number;
  exit_code: number | null;
  summary: string;
  artifacts: ArtifactState[];
  replaced_by: string;
  resource_class: string;
  route: RouteState | null;
  node_id: string;
  node_name: string;
  ran_on: string;
  waiting_reason: string;
  needs_signing: boolean;
  signed_with: SignedWithState | null;
  build_number: number | null;
  retry_of: string;
  end_reason: string;
  position: number;
  eta_at: number | null;
  node_required: boolean;
  manual_window: ManualWindowState | null;
  heavy_type: string;
  requires: string[];
  title: string;
  app_key: string;
  channel: string;
  progress_percent: number | null;
  progress_label: string;
}

export interface QueueStatusState {
  paused: boolean;
  paused_by: string;
  paused_at: number | null;
  length: number;
  running_job_id: string;
  manual_window: ManualWindowState | null;
}

export interface SignOffRequestRecord {
  request_id: string;
  job_id: string;
  thread_id: string;
  app_key: string;
  version: string;
  build_number: number;
  kind: string;
  required_signers: number;
  signers: MemberRefState[];
  state: string;
  expires_at: number;
}

export interface ProjectRecord {
  id: string;
  organization_id: string;
  name: string;
  stage: string;
  default_backend: string;
  feishu_group_id: string;
  feishu_base_app: string;
  repository_ids: string[];
  created_at: number;
  version: number;
  department_id: string;
}

export interface BoardCardState {
  backlog_item_id: string;
  column: string;
  sort_key: string;
  version: number;
}

export interface SyncConflictState {
  field: string;
  local_json: string;
  remote_json: string;
  base_json: string;
}

export interface BacklogItemRecord {
  id: string;
  project_id: string;
  key: string;
  title: string;
  fields_json: string;
  version: number;
  feishu_record_id: string;
  sync_state: string;
  conflicts: SyncConflictState[];
  updated_by: string;
  updated_at: number;
  card: BoardCardState | null;
}

export interface DailyLogEntryRecord {
  id: string;
  project_id: string;
  day: string;
  kind: string;
  ref: string;
  body: string;
  at: number;
}

export interface RoleGrantRecord {
  member_id: string;
  role: string;
  scope: string;
  granted_by: string;
  granted_at: number;
  expires_at: number | null;
  reason: string;
  grant_id: string;
}

export interface MemberRecord {
  id: string;
  name: string;
  status: string;
  feishu_open_id: string;
  feishu_union_id: string;
  language: string;
  git_name: string;
  git_email: string;
  github_login: string;
  department_id: string;
  department_name: string;
  provisioned_by: string;
  provisioned_at: number | null;
  deactivated_at: number | null;
  deactivated_by: string;
  last_sign_in_at: number | null;
  roles: RoleGrantRecord[];
  project_ids: string[];
  is_owner: boolean;
  version: number;
  focus_until: number | null;
}

export interface NotificationRecord {
  id: string;
  kind: string;
  ref: string;
  state: string;
  held_until: number | null;
  at: number;
  title_key: string;
  params: Record<string, string>;
  link: string;
}

export interface SettingRecord {
  key: string;
  scope: string;
  value_json: string;
  default_json: string;
  is_set: boolean;
  version: number;
  updated_by: string;
  updated_at: number | null;
  edit_role: string;
}

export interface PrivacyRecord {
  current_version: number;
  acked_version: number;
  needs_ack: boolean;
}

export interface OwnershipTransferRecord {
  id: string;
  from: MemberRefState | null;
  to: MemberRefState | null;
  started_at: number;
  expires_at: number;
  state: string;
  resolved_at: number | null;
}

export interface AlertRoutedRecord {
  alert_id: string;
  escalation_level: number;
}

export interface HubProfileState {
  name: string;
  memory_bytes: number;
  disk_class: string;
  forced: boolean;
  restart_needed: boolean;
  display_name: string;
  display_key: string;
  detected: string;
}

export interface DegradedReasonState {
  kind: string;
  since: number;
  expected_until: number | null;
  expected_duration_s: number | null;
  params: Record<string, string>;
}

export interface MemoryStatusState {
  pressure: string;
  used_bytes: number;
  total_bytes: number;
  swap_bytes: number;
  compressed_bytes: number;
  swap_writes_today_bytes: number;
}

export interface DiskStatusState {
  used_percent: number;
  level: number;
  free_bytes: number;
}

export interface HubQueueStatusState {
  paused: boolean;
  paused_by: string;
  paused_at: number | null;
  length: number;
  running_job_id: string;
  running_route: string;
}

export interface WindowStatusState {
  enabled: boolean;
  effective: boolean;
  active: boolean;
  manual: boolean;
  manual_by: string;
  manual_at: number | null;
  start: string;
  end: string;
  days: string[];
  next_start_at: number | null;
  next_end_at: number | null;
  state: string;
  heavy_jobs_waiting: number;
  config_version: number;
}

export interface UpsStatusState {
  present: boolean;
  on_battery: boolean;
  percent: number;
  minutes_left: number;
  state: string;
}

export interface KillSwitchStatusState {
  on: boolean;
  scope: string;
  include_build_intake: boolean;
}

export interface AlertCountsState {
  open: number;
  critical: number;
  warning: number;
  info: number;
  unacknowledged: number;
}

export interface OnDutyPersonState {
  member_id: string;
  name: string;
  until: number;
}

export interface OnDutyNowState {
  primary: OnDutyPersonState | null;
  backup: OnDutyPersonState | null;
  roster_configured: boolean;
}

export interface HubStatusState {
  sent_at: number;
  degraded: DegradedReasonState[];
  affects_me: string[];
  memory: MemoryStatusState | null;
  disk: DiskStatusState | null;
  queue: HubQueueStatusState | null;
  profile: HubProfileState | null;
  window: WindowStatusState | null;
  ups: UpsStatusState | null;
  kill_switch: KillSwitchStatusState | null;
  recovering: boolean;
  alerts: AlertCountsState | null;
  on_duty: OnDutyNowState | null;
}

export interface HeaderIndicatorState {
  visible: boolean;
  primary_kind: string;
  extra_count: number;
  affects_me: string[];
}

export interface AlertRecord {
  id: string;
  kind: string;
  severity: string;
  state: string;
  source: string;
  subject_ref: string;
  title_key: string;
  params: Record<string, string>;
  created_at: number;
  last_seen_at: number;
  count: number;
  routed_to: MemberRefState | null;
  escalation_level: number;
  assigned_to: MemberRefState | null;
  acked_by: MemberRefState | null;
  acked_at: number | null;
  resolved_by: MemberRefState | null;
  resolved_at: number | null;
  note: string;
  dedupe_key: string;
}

export interface NodeResourcesState {
  cpu_cores: number;
  mem_bytes: number;
  disk_free_bytes: number;
  disk_total_bytes: number;
  load1: number;
  node_time_ms: number;
}

export interface NodeCheckState {
  key: string;
  state: string;
  detail_key: string;
  args: Record<string, string>;
  at: number;
}

export interface BuildNodeRecord {
  id: string;
  name: string;
  os: string;
  arch: string;
  owner: MemberRefState | null;
  state: string;
  capabilities: string[];
  labels: string[];
  pinned_kinds: string[];
  trusted_signing: boolean;
  overflow: boolean;
  enabled: boolean;
  resources: NodeResourcesState | null;
  last_seen_at: number | null;
  version: string;
  cert_not_after: number | null;
  running_job_id: string;
  checks: NodeCheckState[];
  setup_step: number | null;
  clock_skew_ms: number | null;
  health: string[];
  registered_by: string;
  created_at: number;
  version_row: number;
}

export interface TwoPersonRequestRecord {
  id: string;
  action: string;
  target: string;
  summary: string;
  initiator: MemberRefState | null;
  initiated_at: number;
  expires_at: number;
  needs_super_admin: boolean;
  state: string;
  second: MemberRefState | null;
  second_at: number | null;
  solo_due_at: number | null;
  result: string;
}

export interface HubGuardState {
  guard: string;
  level: string;
  detail: string;
}

export interface MissedJobRefState {
  job: string;
  due_at: number;
  reason: string;
}

export interface HandoverItemRecord {
  id: string;
  handover_id: string;
  kind: string;
  ref: string;
  summary: string;
  suggested_to: MemberRefState | null;
  state: string;
  resolved_to: MemberRefState | null;
  resolved_by: string;
  resolved_at: number | null;
  note: string;
}

export interface HandoverRecord {
  handover_id: string;
  member_id: string;
  open_items: number;
  completed: boolean;
  items: HandoverItemRecord[];
}

export interface ExclusiveWindowSettingState {
  enabled: boolean;
  start: string;
  end: string;
  days: string[];
  tz: string;
}

export interface WindowChangedRecord {
  setting: ExclusiveWindowSettingState | null;
  version: number;
  by: string;
  derived_times: Record<string, string>;
}

export interface TestCheckState {
  key: string;
  state: string;
  error_text: string;
  duration_ms: number;
  facts: Record<string, string>;
}

export interface TestResultState {
  test_id: string;
  state: string;
  checks: TestCheckState[];
  started_at: number;
  ended_at: number | null;
  summary: string;
}

export interface TestRecord {
  test_id: string;
  kind: string;
  subject_id: string;
  result: TestResultState | null;
}

export interface BackupTargetRecord {
  id: string;
  name: string;
  kind: string;
  secret_set: boolean;
  extra_recipients: string[];
  enabled: boolean;
  last_test: TestResultState | null;
  last_backup_at: number | null;
  last_restore_test: TestResultState | null;
  version: number;
}

export interface StorageStatusRecord {
  archive_status: string;
  last_push_at: number | null;
  lag_seconds: number | null;
  targets: BackupTargetRecord[];
}

export interface CloudRunnerRecord {
  id: string;
  name: string;
  provider: string;
  repository: string;
  labels: string[];
  secret_set: boolean;
  cost_per_minute_note: string;
  spend_cap_micro: number | null;
  spend_month_micro: number;
  enabled: boolean;
  last_test: TestResultState | null;
  version: number;
}

export interface SettingChangedRecord {
  key: string;
  scope: string;
  old_json: string;
  new_json: string;
  version: number;
  by: string;
}

export interface PrivacyAckRecord {
  member_id: string;
  version: number;
  client: string;
  device_id: string;
}

export interface WindowsSigningConfigState {
  pfx_devinfo_path: string;
  thumbprint: string;
  timestamp_url: string;
  external_endpoint: string;
  external_secret_ref: string;
}

export interface WindowsSigningProviderRecord {
  provider: string;
  label_key: string;
  publisher_subject: string;
  cert_expires_at: number | null;
  last_test: TestResultState | null;
  config: WindowsSigningConfigState | null;
  version: number;
}

export interface DeveloperAccountRecord {
  id: string;
  platform: string;
  account_key: string;
  status: string;
  last_check: TestResultState | null;
  confirmed_by: MemberRefState | null;
  confirmed_at: number | null;
  version: number;
}

export interface TeamMirrorState {
  enabled: boolean;
  org: string;
  team: string;
}

export interface DevinfoRemoteRecord {
  url: string;
  auth_kind: string;
  secret_set: boolean;
  ssh_public_key: string;
  host_key_fingerprint: string;
  team_mirror: TeamMirrorState | null;
  drift_lines: string[];
  drift_reported_at: number | null;
  last_test: TestResultState | null;
  version: number;
}

export interface ChecklistLinkState {
  title_key: string;
  url: string;
}

export interface ChecklistStepRecord {
  run_id: string;
  index: number;
  key: string;
  status: string;
  description_key: string;
  links: ChecklistLinkState[];
  command: string;
  detail: string;
  auto_detected: boolean;
  required: boolean;
  updated_at: number | null;
}

export interface ChecklistRunRecord {
  id: string;
  kind: string;
  subject: string;
  started_by: MemberRefState | null;
  started_at: number;
  status: string;
  ended_at: number | null;
  steps: ChecklistStepRecord[];
}

export interface DevinfoPinRecord {
  commit_sha: string;
  pinned_by: MemberRefState | null;
  pinned_at: number;
  verify_job_id: string;
}

export interface CredentialExpiryRecord {
  id: string;
  kind: string;
  path: string;
  app_key: string;
  platform: string;
  expires_at: number | null;
  level: string;
}

export interface SigningEventRecord {
  id: string;
  job_id: string;
  initiator: MemberRefState | null;
  commit_sha: string;
  files: string[];
  purpose: string;
  result: string;
  at: number;
}

export interface WallLineState {
  sender_name: string;
  text: string;
  at: number;
  is_agent: boolean;
}

export interface WallThreadState {
  thread_id: string;
  project_id: string;
  title: string;
  status: string;
  active_member_names: string[];
  recent: WallLineState[];
  updated_at: number;
}

export interface WallQueueState {
  length: number;
  running_job_id: string;
  running_title: string;
  running_route_label: string;
  log_tail: string[];
  heavy_window_start: string;
  heavy_window_end: string;
  heavy_window_active: boolean;
  run_now_by_name: string;
  run_now_at: number | null;
}

export interface WallProjectState {
  project_id: string;
  name: string;
  stage: string;
  open_threads: number;
  running_turns: number;
}

// ---------- Low-level conversion & cloning helpers ----------

/** Convert a protobuf enum number to its canonical protobuf enum value name (e.g. `THREAD_STATUS_IDLE`). */
export function enumName(schema: DescEnum, value: number): string {
  const entry = schema.value[value];
  return entry ? entry.name : String(value);
}

/** Deterministic codepoint comparison matching Go's `strings.Compare`. */
export function compareCodepoints(a: string, b: string): number {
  if (a < b) return -1;
  if (a > b) return 1;
  return 0;
}

export function optNum(v: bigint | number | undefined | null): number | null {
  return v === undefined || v === null ? null : Number(v);
}

export function bytesToBase64(bytes: Uint8Array): string {
  if (bytes.length === 0) return '';
  let bin = '';
  for (let i = 0; i < bytes.length; i++) {
    bin += String.fromCharCode(bytes[i]);
  }
  return btoa(bin);
}

export function base64ToBytes(b64: string): Uint8Array {
  if (!b64) return new Uint8Array(0);
  const bin = atob(b64);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) {
    out[i] = bin.charCodeAt(i);
  }
  return out;
}

export function concatBytes(a: Uint8Array, b: Uint8Array): Uint8Array {
  if (a.length === 0) return b.slice();
  if (b.length === 0) return a.slice();
  const out = new Uint8Array(a.length + b.length);
  out.set(a, 0);
  out.set(b, a.length);
  return out;
}

export function cloneState<T>(value: T): T {
  return structuredClone(value);
}

export function cloneStringMap(m: Record<string, string> | undefined): Record<string, string> {
  const out: Record<string, string> = {};
  if (!m) return out;
  for (const [k, v] of Object.entries(m)) {
    out[k] = v;
  }
  return out;
}

export function cloneBoolMap(m: Record<string, boolean> | undefined): Record<string, boolean> {
  const out: Record<string, boolean> = {};
  if (!m) return out;
  for (const [k, v] of Object.entries(m)) {
    out[k] = v;
  }
  return out;
}

export function memberRefFromProto(m: MemberRef | undefined): MemberRefState | null {
  if (!m) return null;
  return {
    member_id: m.memberId,
    name: m.name
  };
}

export function blobRefFromProto(b: BlobRef | undefined): BlobRefState | null {
  if (!b) return null;
  return {
    sha256: b.sha256,
    size_bytes: Number(b.sizeBytes),
    content_type: b.contentType,
    name: b.name
  };
}

export function attachmentsFromProto(list: readonly Attachment[]): AttachmentState[] {
  return list.map((a) => ({
    blob: blobRefFromProto(a.blob),
    preview_sha256: a.previewSha256
  }));
}

export function reactionsFromProto(list: readonly Reaction[]): ReactionState[] {
  return list.map((r) => ({
    emoji: r.emoji,
    member_ids: [...r.memberIds]
  }));
}

export function messageFromProto(m: Message | undefined): MessageRecord {
  if (!m) {
    return {
      id: '',
      thread_id: '',
      seq: 0,
      sender_id: '',
      client_msg_id: '',
      kind: enumName(MessageKindSchema, 0),
      mode: enumName(MessageModeSchema, 0),
      state: enumName(MessageStateSchema, 0),
      text: '',
      attachments: [],
      turn_id: '',
      created_at: 0,
      reactions: [],
      reply_to_id: ''
    };
  }
  return {
    id: m.id,
    thread_id: m.threadId,
    seq: Number(m.seq),
    sender_id: m.senderId,
    client_msg_id: m.clientMsgId,
    kind: enumName(MessageKindSchema, m.kind),
    mode: enumName(MessageModeSchema, m.mode),
    state: enumName(MessageStateSchema, m.state),
    text: m.text,
    attachments: attachmentsFromProto(m.attachments),
    turn_id: m.turnId,
    created_at: Number(m.createdAt),
    reactions: reactionsFromProto(m.reactions),
    reply_to_id: m.replyToId
  };
}

export function threadFromProto(t: Thread | undefined): ThreadRecord | null {
  if (!t) return null;
  return {
    id: t.id,
    project_id: t.projectId,
    visibility: enumName(ThreadVisibilitySchema, t.visibility),
    creator_id: t.creatorId,
    title: t.title,
    status: enumName(ThreadStatusSchema, t.status),
    backend_override: t.backendOverride,
    repository_id: t.repositoryId,
    branch: t.branch,
    parent_thread_id: t.parentThreadId,
    parent_seq: Number(t.parentSeq),
    budget_cap_micro: optNum(t.budgetCapMicro),
    last_seq: Number(t.lastSeq),
    created_at: Number(t.createdAt),
    updated_at: Number(t.updatedAt),
    queued_messages: t.queuedMessages,
    waiting_reason: t.waitingReason,
    unread: Number(t.unread)
  };
}

export function turnFromProto(t: Turn | undefined): TurnRecord | null {
  if (!t) return null;
  return {
    id: t.id,
    thread_id: t.threadId,
    initiator_id: t.initiatorId,
    cosender_ids: [...t.cosenderIds],
    state: enumName(TurnStateSchema, t.state),
    backend: t.backend,
    profile: t.profile,
    model: t.model,
    effort: t.effort,
    started_at: optNum(t.startedAt),
    ended_at: optNum(t.endedAt),
    tokens_in: Number(t.tokensIn),
    tokens_out: Number(t.tokensOut),
    cost_micro: Number(t.costMicro),
    end_reason: t.endReason,
    merged_message_seqs: t.mergedMessageSeqs.map((s) => Number(s))
  };
}

export function routeFromProto(r: Route | undefined): RouteState | null {
  if (!r) return null;
  return {
    kind: enumName(RouteKindSchema, r.kind),
    node_id: r.nodeId,
    node_name: r.nodeName,
    cloud_runner_id: r.cloudRunnerId,
    cloud_runner_name: r.cloudRunnerName,
    label: r.label,
    reason_key: r.reasonKey
  };
}

export function signedWithFromProto(s: SignedWith | undefined): SignedWithState | null {
  if (!s) return null;
  return {
    app_key: s.appKey,
    method: s.method,
    devinfo_commit: s.devinfoCommit,
    label: s.label
  };
}

export function manualWindowFromProto(m: ManualWindow | undefined): ManualWindowState | null {
  if (!m) return null;
  return {
    by: m.by,
    by_name: m.byName,
    at: Number(m.at)
  };
}

export function artifactsFromProto(list: readonly Artifact[]): ArtifactState[] {
  return list.map((a) => ({
    name: a.name,
    sha256: a.sha256,
    size_bytes: Number(a.sizeBytes),
    retention_class: a.retentionClass
  }));
}

export function buildJobFromProto(j: BuildJob | undefined): BuildJobRecord {
  if (!j) {
    return {
      id: '',
      kind: enumName(JobKindSchema, 0),
      project_id: '',
      thread_id: '',
      turn_id: '',
      initiator_id: '',
      priority: enumName(JobPrioritySchema, 0),
      state: enumName(JobStateSchema, 0),
      enqueued_at: 0,
      started_at: null,
      ended_at: null,
      cmd: '',
      cwd_rel: '',
      src_commit: '',
      timeout_s: 0,
      exit_code: null,
      summary: '',
      artifacts: [],
      replaced_by: '',
      resource_class: enumName(ResourceClassSchema, 0),
      route: null,
      node_id: '',
      node_name: '',
      ran_on: '',
      waiting_reason: '',
      needs_signing: false,
      signed_with: null,
      build_number: null,
      retry_of: '',
      end_reason: '',
      position: 0,
      eta_at: null,
      node_required: false,
      manual_window: null,
      heavy_type: '',
      requires: [],
      title: '',
      app_key: '',
      channel: '',
      progress_percent: null,
      progress_label: ''
    };
  }
  return {
    id: j.id,
    kind: enumName(JobKindSchema, j.kind),
    project_id: j.projectId,
    thread_id: j.threadId,
    turn_id: j.turnId,
    initiator_id: j.initiatorId,
    priority: enumName(JobPrioritySchema, j.priority),
    state: enumName(JobStateSchema, j.state),
    enqueued_at: Number(j.enqueuedAt),
    started_at: optNum(j.startedAt),
    ended_at: optNum(j.endedAt),
    cmd: j.cmd,
    cwd_rel: j.cwdRel,
    src_commit: j.srcCommit,
    timeout_s: j.timeoutS,
    exit_code: optNum(j.exitCode),
    summary: j.summary,
    artifacts: artifactsFromProto(j.artifacts),
    replaced_by: j.replacedBy,
    resource_class: enumName(ResourceClassSchema, j.resourceClass),
    route: routeFromProto(j.route),
    node_id: j.nodeId,
    node_name: j.nodeName,
    ran_on: j.ranOn,
    waiting_reason: j.waitingReason,
    needs_signing: j.needsSigning,
    signed_with: signedWithFromProto(j.signedWith),
    build_number: optNum(j.buildNumber),
    retry_of: j.retryOf,
    end_reason: j.endReason,
    position: j.position,
    eta_at: optNum(j.etaAt),
    node_required: j.nodeRequired,
    manual_window: manualWindowFromProto(j.manualWindow),
    heavy_type: j.heavyType,
    requires: [...j.requires],
    title: j.title,
    app_key: j.appKey,
    channel: j.channel,
    progress_percent: null,
    progress_label: ''
  };
}

export function applyBuildJobPayload(
  existing: BuildJobRecord | null,
  p: BuildJobPayload,
  kind: string
): BuildJobRecord {
  let rec: BuildJobRecord;
  if (p.job) {
    rec = buildJobFromProto(p.job);
    if (existing) {
      rec.progress_percent = existing.progress_percent;
      rec.progress_label = existing.progress_label;
    }
  } else if (existing) {
    rec = cloneState(existing);
  } else {
    rec = buildJobFromProto(undefined);
  }

  if (p.position !== 0 || kind === 'build.job.position') {
    rec.position = p.position;
  }
  if (kind === 'build.job.queued' || kind === 'build.job.position') {
    rec.eta_at = optNum(p.etaAt);
  } else if (p.etaAt !== undefined) {
    rec.eta_at = Number(p.etaAt);
  }
  if (p.route) {
    rec.route = routeFromProto(p.route);
  }
  if (
    kind === 'build.job.started' &&
    (rec.state === '' || rec.state === enumName(JobStateSchema, JobState.UNSPECIFIED))
  ) {
    rec.state = enumName(JobStateSchema, JobState.RUNNING);
  }
  if (kind === 'build.job.progress') {
    rec.progress_percent = optNum(p.percent);
    rec.progress_label = p.label;
  }
  if (kind === 'build.job.ended') {
    if (p.summary !== '') {
      rec.summary = p.summary;
    }
    rec.progress_percent = null;
    rec.progress_label = '';
  }
  return rec;
}

export function applyBuildJobRouted(j: BuildJobRecord, p: BuildJobRouted): void {
  if (p.route) {
    j.route = routeFromProto(p.route);
    if (p.route.nodeId !== '') {
      j.node_id = p.route.nodeId;
    }
    if (p.route.nodeName !== '') {
      j.node_name = p.route.nodeName;
    }
  }
  if (p.node !== '' && j.node_name === '') {
    j.node_name = p.node;
  }
  j.node_required = p.nodeRequired;
}

export function findBuildJob(list: BuildJobRecord[], id: string): BuildJobRecord | null {
  for (const item of list) {
    if (item.id === id) return item;
  }
  return null;
}

export function upsertBuildJob(list: BuildJobRecord[], rec: BuildJobRecord): BuildJobRecord[] {
  const idx = list.findIndex((j) => j.id === rec.id);
  if (idx >= 0) {
    list[idx] = rec;
    return list;
  }
  list.push(rec);
  return list;
}

export function upsertThreadRecord(list: ThreadRecord[], rec: ThreadRecord): ThreadRecord[] {
  const idx = list.findIndex((t) => t.id === rec.id);
  if (idx >= 0) {
    list[idx] = rec;
    return list;
  }
  list.push(rec);
  return list;
}

export function queueStatusFromProto(s: QueueStatus | undefined): QueueStatusState | null {
  if (!s) return null;
  return {
    paused: s.paused,
    paused_by: s.pausedBy,
    paused_at: optNum(s.pausedAt),
    length: s.length,
    running_job_id: s.runningJobId,
    manual_window: manualWindowFromProto(s.manualWindow)
  };
}

export function signOffFromProto(s: SignOffRequest | undefined): SignOffRequestRecord {
  if (!s) {
    return {
      request_id: '',
      job_id: '',
      thread_id: '',
      app_key: '',
      version: '',
      build_number: 0,
      kind: '',
      required_signers: 0,
      signers: [],
      state: enumName(SignOffStateSchema, 0),
      expires_at: 0
    };
  }
  return {
    request_id: s.requestId,
    job_id: s.jobId,
    thread_id: s.threadId,
    app_key: s.appKey,
    version: s.version,
    build_number: Number(s.buildNumber),
    kind: s.kind,
    required_signers: s.requiredSigners,
    signers: s.signers.map((ref) => ({ member_id: ref.memberId, name: ref.name })),
    state: enumName(SignOffStateSchema, s.state),
    expires_at: Number(s.expiresAt)
  };
}

export function upsertSignOff(list: SignOffRequestRecord[], rec: SignOffRequestRecord): void {
  const idx = list.findIndex((item) => item.request_id === rec.request_id);
  if (idx >= 0) {
    list[idx] = rec;
  } else {
    list.push(rec);
  }
}

export function roleGrantFromProto(g: RoleGrant | undefined): RoleGrantRecord {
  if (!g) {
    return {
      member_id: '',
      role: enumName(RoleSchema, 0),
      scope: '',
      granted_by: '',
      granted_at: 0,
      expires_at: null,
      reason: '',
      grant_id: ''
    };
  }
  return {
    member_id: g.memberId,
    role: enumName(RoleSchema, g.role),
    scope: g.scope,
    granted_by: g.grantedBy,
    granted_at: Number(g.grantedAt),
    expires_at: optNum(g.expiresAt),
    reason: g.reason,
    grant_id: g.grantId
  };
}

export function roleGrantKey(g: RoleGrantRecord): string {
  if (g.grant_id !== '') return g.grant_id;
  return `${g.member_id}|${g.role}|${g.scope}`;
}

export function memberFromProto(m: Member | undefined): MemberRecord | null {
  if (!m) return null;
  return {
    id: m.id,
    name: m.name,
    status: enumName(MemberStatusSchema, m.status),
    feishu_open_id: m.feishuOpenId,
    feishu_union_id: m.feishuUnionId,
    language: m.language,
    git_name: m.gitName,
    git_email: m.gitEmail,
    github_login: m.githubLogin,
    department_id: m.departmentId,
    department_name: m.departmentName,
    provisioned_by: m.provisionedBy,
    provisioned_at: optNum(m.provisionedAt),
    deactivated_at: optNum(m.deactivatedAt),
    deactivated_by: m.deactivatedBy,
    last_sign_in_at: optNum(m.lastSignInAt),
    roles: m.roles.map((r) => roleGrantFromProto(r)),
    project_ids: [...m.projectIds],
    is_owner: m.isOwner,
    version: Number(m.version),
    focus_until: optNum(m.focusUntil)
  };
}

export function ownershipTransferFromProto(
  t: OwnershipTransfer | undefined
): OwnershipTransferRecord | null {
  if (!t) return null;
  return {
    id: t.id,
    from: memberRefFromProto(t.from),
    to: memberRefFromProto(t.to),
    started_at: Number(t.startedAt),
    expires_at: Number(t.expiresAt),
    state: enumName(OwnershipTransferStateSchema, t.state),
    resolved_at: optNum(t.resolvedAt)
  };
}

export function testResultFromProto(tr: TestResult | undefined): TestResultState | null {
  if (!tr) return null;
  return {
    test_id: tr.testId,
    state: enumName(TestStateSchema, tr.state),
    checks: tr.checks.map((c) => ({
      key: c.key,
      state: enumName(CheckStateSchema, c.state),
      error_text: c.errorText,
      duration_ms: Number(c.durationMs),
      facts: cloneStringMap(c.facts)
    })),
    started_at: Number(tr.startedAt),
    ended_at: optNum(tr.endedAt),
    summary: tr.summary
  };
}
