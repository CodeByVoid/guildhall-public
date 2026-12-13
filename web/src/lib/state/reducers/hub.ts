// Pure reducer for topic `hub` and connection-wide `HubStatus` frames
// (matches `backend/internal/stream/reducers/hub.go`, Dev Plan §2.7, Master Plan C2).

import {
  AlertSeverity,
  AlertSeveritySchema,
  AlertState,
  AlertStateSchema,
  type Alert,
  type AlertCounts
} from '$lib/gen/guildhall/v1/alerts_pb';
import { JobKindSchema } from '$lib/gen/guildhall/v1/build_pb';
import {
  ChecklistKindSchema,
  ChecklistRunStatusSchema,
  ChecklistStepStatusSchema,
  type ChecklistRun
} from '$lib/gen/guildhall/v1/checklist_pb';
import { CloudRunnerProviderSchema, type CloudRunner } from '$lib/gen/guildhall/v1/cloudrunner_pb';
import { CheckStateSchema, TwoPersonState, TwoPersonStateSchema } from '$lib/gen/guildhall/v1/common_pb';
import {
  DeveloperPlatformSchema,
  DeveloperAccountStatusSchema,
  type DeveloperAccount
} from '$lib/gen/guildhall/v1/devaccounts_pb';
import {
  HandoverItemKindSchema,
  HandoverItemStateSchema,
  type HandoverItem
} from '$lib/gen/guildhall/v1/handover_pb';
import {
  DegradedKind,
  DegradedKindSchema,
  MemoryPressureSchema,
  ProfileNameSchema,
  UpsStateSchema,
  WindowStateSchema,
  type HubProfile,
  type HubStatus,
  type WindowStatus
} from '$lib/gen/guildhall/v1/hubstatus_pb';
import { TwoPersonActionSchema, type TwoPersonRequest } from '$lib/gen/guildhall/v1/members_pb';
import { NodeOsSchema, NodeStateSchema, type BuildNode } from '$lib/gen/guildhall/v1/node_pb';
import type { OnDutyNow } from '$lib/gen/guildhall/v1/onduty_pb';
import { SettingScopeSchema } from '$lib/gen/guildhall/v1/settings_pb';
import {
  WindowsSigningProviderKindSchema,
  type DevinfoRemote,
  type WindowsSigningProvider
} from '$lib/gen/guildhall/v1/signing_pb';
import {
  GitAuthKindSchema,
  ArchiveRemoteStatusSchema,
  BackupTargetKindSchema,
  type BackupTarget
} from '$lib/gen/guildhall/v1/storage_pb';
import type {
  Event as StreamEvent,
  HandoverPayload,
  ServerFrame,
  Snapshot,
  TestPayload
} from '$lib/gen/guildhall/v1/stream_pb';
import { applyResyncFrame, checkTopicMatch, eventGate, reduceBatch, resetForSnapshot } from './protocol';
import {
  cloneState,
  cloneStringMap,
  compareCodepoints,
  enumName,
  memberFromProto,
  memberRefFromProto,
  optNum,
  ownershipTransferFromProto,
  roleGrantFromProto,
  roleGrantKey,
  testResultFromProto,
  type AlertCountsState,
  type AlertRecord,
  type BackupTargetRecord,
  type BaseState,
  type BuildNodeRecord,
  type ChecklistRunRecord,
  type CloudRunnerRecord,
  type DeveloperAccountRecord,
  type DevinfoRemoteRecord,
  type HandoverItemRecord,
  type HandoverRecord,
  type HeaderIndicatorState,
  type HubGuardState,
  type HubProfileState,
  type HubStatusState,
  type MemberRecord,
  type MissedJobRefState,
  type OnDutyNowState,
  type OwnershipTransferRecord,
  type PrivacyAckRecord,
  type RoleGrantRecord,
  type SettingChangedRecord,
  type StorageStatusRecord,
  type TestRecord,
  type TwoPersonRequestRecord,
  type WindowChangedRecord,
  type WindowStatusState,
  type WindowsSigningProviderRecord
} from './types';

export interface HubState extends BaseState {
  status: HubStatusState | null;
  header_indicator: HeaderIndicatorState;
  open_alerts: AlertRecord[];
  on_duty: OnDutyNowState | null;
  nodes: BuildNodeRecord[];
  nodes_count: number;
  pending_two_person: TwoPersonRequestRecord[];
  guards: Record<string, HubGuardState>;
  missed_schedules: MissedJobRefState[];
  members: MemberRecord[];
  roles: RoleGrantRecord[];
  ownership_transfer: OwnershipTransferRecord | null;
  handovers: HandoverRecord[];
  window_setting: WindowChangedRecord | null;
  storage: StorageStatusRecord | null;
  tests: TestRecord[];
  cloud_runners: CloudRunnerRecord[];
  settings: SettingChangedRecord[];
  client_errors_count: number;
  recent_privacy_acks: PrivacyAckRecord[];
  windows_signing_provider: WindowsSigningProviderRecord | null;
  developer_accounts: DeveloperAccountRecord[];
  devinfo_remote: DevinfoRemoteRecord | null;
  checklists: ChecklistRunRecord[];
}

export function newHubState(): HubState {
  return {
    topic: 'hub',
    last_seq: 0,
    has_snapshot: false,
    needs_resync: false,
    resync_reason: '',
    resync_from_seq: 0,
    last_outcome: '',
    status: null,
    header_indicator: {
      visible: false,
      primary_kind: '',
      extra_count: 0,
      affects_me: []
    },
    open_alerts: [],
    on_duty: null,
    nodes: [],
    nodes_count: 0,
    pending_two_person: [],
    guards: {},
    missed_schedules: [],
    members: [],
    roles: [],
    ownership_transfer: null,
    handovers: [],
    window_setting: null,
    storage: null,
    tests: [],
    cloud_runners: [],
    settings: [],
    client_errors_count: 0,
    recent_privacy_acks: [],
    windows_signing_provider: null,
    developer_accounts: [],
    devinfo_remote: null,
    checklists: []
  };
}

export function degradedPriority(kind: string): number {
  switch (kind) {
    case enumName(DegradedKindSchema, DegradedKind.HUB_UNREACHABLE):
      return 1;
    case enumName(DegradedKindSchema, DegradedKind.ON_BATTERY):
      return 2;
    case enumName(DegradedKindSchema, DegradedKind.MEMORY_PRESSURE):
      return 3;
    case enumName(DegradedKindSchema, DegradedKind.DISK_LOW):
      return 4;
    case enumName(DegradedKindSchema, DegradedKind.QUEUE_PAUSED):
      return 5;
    case enumName(DegradedKindSchema, DegradedKind.WINDOW_ACTIVE):
      return 6;
    default:
      return 99;
  }
}

export function sortDegradedKinds(kinds: readonly string[]): string[] {
  const unspec = enumName(DegradedKindSchema, DegradedKind.UNSPECIFIED);
  const seen = new Set<string>();
  const out: string[] = [];
  for (const k of kinds) {
    if (k === '' || k === unspec || seen.has(k)) continue;
    seen.add(k);
    out.push(k);
  }
  out.sort((a, b) => {
    const pa = degradedPriority(a);
    const pb = degradedPriority(b);
    if (pa !== pb) return pa - pb;
    return compareCodepoints(a, b);
  });
  return out;
}

/** Canonical global header indicator projection matching Dev Plan §2.7 and Master Plan C2. */
export function deriveHeaderIndicator(status: HubStatusState | null): HeaderIndicatorState {
  if (!status || status.degraded.length === 0) {
    return {
      visible: false,
      primary_kind: '',
      extra_count: 0,
      affects_me: status ? sortDegradedKinds(status.affects_me) : []
    };
  }
  const sorted = sortDegradedKinds(status.degraded.map((r) => r.kind));
  if (sorted.length === 0) {
    return {
      visible: false,
      primary_kind: '',
      extra_count: 0,
      affects_me: sortDegradedKinds(status.affects_me)
    };
  }
  return {
    visible: true,
    primary_kind: sorted[0],
    extra_count: sorted.length - 1,
    affects_me: sortDegradedKinds(status.affects_me)
  };
}

export function hubProfileFromProto(p: HubProfile | undefined): HubProfileState | null {
  if (!p) return null;
  return {
    name: enumName(ProfileNameSchema, p.name),
    memory_bytes: Number(p.memoryBytes),
    disk_class: p.diskClass,
    forced: p.forced,
    restart_needed: p.restartNeeded,
    display_name: p.displayName,
    display_key: p.displayKey,
    detected: enumName(ProfileNameSchema, p.detected)
  };
}

export function windowStatusFromProto(w: WindowStatus | undefined): WindowStatusState | null {
  if (!w) return null;
  return {
    enabled: w.enabled,
    effective: w.effective,
    active: w.active,
    manual: w.manual,
    manual_by: w.manualBy,
    manual_at: optNum(w.manualAt),
    start: w.start,
    end: w.end,
    days: [...w.days],
    next_start_at: optNum(w.nextStartAt),
    next_end_at: optNum(w.nextEndAt),
    state: enumName(WindowStateSchema, w.state),
    heavy_jobs_waiting: w.heavyJobsWaiting,
    config_version: Number(w.configVersion)
  };
}

export function alertCountsFromProto(c: AlertCounts | undefined): AlertCountsState | null {
  if (!c) return null;
  return {
    open: c.open,
    critical: c.critical,
    warning: c.warning,
    info: c.info,
    unacknowledged: c.unacknowledged
  };
}

export function onDutyNowFromProto(o: OnDutyNow | undefined): OnDutyNowState | null {
  if (!o) return null;
  return {
    primary: o.primary
      ? { member_id: o.primary.memberId, name: o.primary.name, until: Number(o.primary.until) }
      : null,
    backup: o.backup
      ? { member_id: o.backup.memberId, name: o.backup.name, until: Number(o.backup.until) }
      : null,
    roster_configured: o.rosterConfigured
  };
}

export function hubStatusFromProto(hs: HubStatus | undefined): HubStatusState | null {
  if (!hs) return null;
  return {
    sent_at: Number(hs.sentAt),
    degraded: hs.degraded.map((d) => ({
      kind: enumName(DegradedKindSchema, d.kind),
      since: Number(d.since),
      expected_until: optNum(d.expectedUntil),
      expected_duration_s: optNum(d.expectedDurationS),
      params: cloneStringMap(d.params)
    })),
    affects_me: hs.affectsMe.map((a) => enumName(DegradedKindSchema, a)),
    memory: hs.memory
      ? {
          pressure: enumName(MemoryPressureSchema, hs.memory.pressure),
          used_bytes: Number(hs.memory.usedBytes),
          total_bytes: Number(hs.memory.totalBytes),
          swap_bytes: Number(hs.memory.swapBytes),
          compressed_bytes: Number(hs.memory.compressedBytes),
          swap_writes_today_bytes: Number(hs.memory.swapWritesTodayBytes)
        }
      : null,
    disk: hs.disk
      ? {
          used_percent: hs.disk.usedPercent,
          level: hs.disk.level,
          free_bytes: Number(hs.disk.freeBytes)
        }
      : null,
    queue: hs.queue
      ? {
          paused: hs.queue.paused,
          paused_by: hs.queue.pausedBy,
          paused_at: optNum(hs.queue.pausedAt),
          length: hs.queue.length,
          running_job_id: hs.queue.runningJobId,
          running_route: hs.queue.runningRoute
        }
      : null,
    profile: hubProfileFromProto(hs.profile),
    window: windowStatusFromProto(hs.window),
    ups: hs.ups
      ? {
          present: hs.ups.present,
          on_battery: hs.ups.onBattery,
          percent: hs.ups.percent,
          minutes_left: hs.ups.minutesLeft,
          state: enumName(UpsStateSchema, hs.ups.state)
        }
      : null,
    kill_switch: hs.killSwitch
      ? {
          on: hs.killSwitch.on,
          scope: hs.killSwitch.scope,
          include_build_intake: hs.killSwitch.includeBuildIntake
        }
      : null,
    recovering: hs.recovering,
    alerts: alertCountsFromProto(hs.alerts),
    on_duty: onDutyNowFromProto(hs.onDuty)
  };
}

function alertFromProto(a: Alert): AlertRecord {
  return {
    id: a.id,
    kind: a.kind,
    severity: enumName(AlertSeveritySchema, a.severity),
    state: enumName(AlertStateSchema, a.state),
    source: a.source,
    subject_ref: a.subjectRef,
    title_key: a.titleKey,
    params: cloneStringMap(a.params),
    created_at: Number(a.createdAt),
    last_seen_at: Number(a.lastSeenAt),
    count: a.count,
    routed_to: memberRefFromProto(a.routedTo),
    escalation_level: a.escalationLevel,
    assigned_to: memberRefFromProto(a.assignedTo),
    acked_by: memberRefFromProto(a.ackedBy),
    acked_at: optNum(a.ackedAt),
    resolved_by: memberRefFromProto(a.resolvedBy),
    resolved_at: optNum(a.resolvedAt),
    note: a.note,
    dedupe_key: a.dedupeKey
  };
}

function buildNodeFromProto(n: BuildNode): BuildNodeRecord {
  return {
    id: n.id,
    name: n.name,
    os: enumName(NodeOsSchema, n.os),
    arch: n.arch,
    owner: memberRefFromProto(n.owner),
    state: enumName(NodeStateSchema, n.state),
    capabilities: [...n.capabilities],
    labels: [...n.labels],
    pinned_kinds: n.pinnedKinds.map((k) => enumName(JobKindSchema, k)),
    trusted_signing: n.trustedSigning,
    overflow: n.overflow,
    enabled: n.enabled,
    resources: n.resources
      ? {
          cpu_cores: n.resources.cpuCores,
          mem_bytes: Number(n.resources.memBytes),
          disk_free_bytes: Number(n.resources.diskFreeBytes),
          disk_total_bytes: Number(n.resources.diskTotalBytes),
          load1: n.resources.load1,
          node_time_ms: Number(n.resources.nodeTimeMs)
        }
      : null,
    last_seen_at: optNum(n.lastSeenAt),
    version: n.version,
    cert_not_after: optNum(n.certNotAfter),
    running_job_id: n.runningJobId,
    checks: n.checks.map((c) => ({
      key: c.key,
      state: enumName(CheckStateSchema, c.state),
      detail_key: c.detailKey,
      args: cloneStringMap(c.args),
      at: Number(c.at)
    })),
    setup_step: optNum(n.setupStep),
    clock_skew_ms: optNum(n.clockSkewMs),
    health: [...n.health],
    registered_by: n.registeredBy,
    created_at: Number(n.createdAt),
    version_row: Number(n.versionRow)
  };
}

function twoPersonFromProto(tp: TwoPersonRequest): TwoPersonRequestRecord {
  return {
    id: tp.id,
    action: enumName(TwoPersonActionSchema, tp.action),
    target: tp.target,
    summary: tp.summary,
    initiator: memberRefFromProto(tp.initiator),
    initiated_at: Number(tp.initiatedAt),
    expires_at: Number(tp.expiresAt),
    needs_super_admin: tp.needsSuperAdmin,
    state: enumName(TwoPersonStateSchema, tp.state),
    second: memberRefFromProto(tp.second),
    second_at: optNum(tp.secondAt),
    solo_due_at: optNum(tp.soloDueAt),
    result: tp.result
  };
}

function handoverItemFromProto(it: HandoverItem): HandoverItemRecord {
  return {
    id: it.id,
    handover_id: it.handoverId,
    kind: enumName(HandoverItemKindSchema, it.kind),
    ref: it.ref,
    summary: it.summary,
    suggested_to: memberRefFromProto(it.suggestedTo),
    state: enumName(HandoverItemStateSchema, it.state),
    resolved_to: memberRefFromProto(it.resolvedTo),
    resolved_by: it.resolvedBy,
    resolved_at: optNum(it.resolvedAt),
    note: it.note
  };
}

function backupTargetFromProto(t: BackupTarget): BackupTargetRecord {
  return {
    id: t.id,
    name: t.name,
    kind: enumName(BackupTargetKindSchema, t.kind),
    secret_set: t.secretSet,
    extra_recipients: [...t.extraRecipients],
    enabled: t.enabled,
    last_test: testResultFromProto(t.lastTest),
    last_backup_at: optNum(t.lastBackupAt),
    last_restore_test: testResultFromProto(t.lastRestoreTest),
    version: Number(t.version)
  };
}

function cloudRunnerFromProto(r: CloudRunner): CloudRunnerRecord {
  return {
    id: r.id,
    name: r.name,
    provider: enumName(CloudRunnerProviderSchema, r.provider),
    repository: r.repository,
    labels: [...r.labels],
    secret_set: r.secretSet,
    cost_per_minute_note: r.costPerMinuteNote,
    spend_cap_micro: optNum(r.spendCapMicro),
    spend_month_micro: Number(r.spendMonthMicro),
    enabled: r.enabled,
    last_test: testResultFromProto(r.lastTest),
    version: Number(r.version)
  };
}

function windowsSigningProviderFromProto(
  p: WindowsSigningProvider | undefined
): WindowsSigningProviderRecord | null {
  if (!p) return null;
  return {
    provider: enumName(WindowsSigningProviderKindSchema, p.provider),
    label_key: p.labelKey,
    publisher_subject: p.publisherSubject,
    cert_expires_at: optNum(p.certExpiresAt),
    last_test: testResultFromProto(p.lastTest),
    config: p.config
      ? {
          pfx_devinfo_path: p.config.pfxDevinfoPath,
          thumbprint: p.config.thumbprint,
          timestamp_url: p.config.timestampUrl,
          external_endpoint: p.config.externalEndpoint,
          external_secret_ref: p.config.externalSecretRef
        }
      : null,
    version: Number(p.version)
  };
}

function developerAccountFromProto(a: DeveloperAccount): DeveloperAccountRecord {
  return {
    id: a.id,
    platform: enumName(DeveloperPlatformSchema, a.platform),
    account_key: a.accountKey,
    status: enumName(DeveloperAccountStatusSchema, a.status),
    last_check: testResultFromProto(a.lastCheck),
    confirmed_by: memberRefFromProto(a.confirmedBy),
    confirmed_at: optNum(a.confirmedAt),
    version: Number(a.version)
  };
}

function devinfoRemoteFromProto(r: DevinfoRemote | undefined): DevinfoRemoteRecord | null {
  if (!r) return null;
  return {
    url: r.url,
    auth_kind: enumName(GitAuthKindSchema, r.authKind),
    secret_set: r.secretSet,
    ssh_public_key: r.sshPublicKey,
    host_key_fingerprint: r.hostKeyFingerprint,
    team_mirror: r.teamMirror
      ? { enabled: r.teamMirror.enabled, org: r.teamMirror.org, team: r.teamMirror.team }
      : null,
    drift_lines: [...r.driftLines],
    drift_reported_at: optNum(r.driftReportedAt),
    last_test: testResultFromProto(r.lastTest),
    version: Number(r.version)
  };
}

function checklistRunFromProto(r: ChecklistRun): ChecklistRunRecord {
  return {
    id: r.id,
    kind: enumName(ChecklistKindSchema, r.kind),
    subject: r.subject,
    started_by: memberRefFromProto(r.startedBy),
    started_at: Number(r.startedAt),
    status: enumName(ChecklistRunStatusSchema, r.status),
    ended_at: optNum(r.endedAt),
    steps: r.steps.map((st) => ({
      run_id: st.runId,
      index: st.index,
      key: st.key,
      status: enumName(ChecklistStepStatusSchema, st.status),
      description_key: st.descriptionKey,
      links: st.links.map((l) => ({ title_key: l.titleKey, url: l.url })),
      command: st.command,
      detail: st.detail,
      auto_detected: st.autoDetected,
      required: st.required,
      updated_at: optNum(st.updatedAt)
    }))
  };
}

function ensureHubStatus(s: HubState): HubStatusState {
  if (!s.status) {
    s.status = {
      sent_at: 0,
      degraded: [],
      affects_me: [],
      memory: null,
      disk: null,
      queue: null,
      profile: null,
      window: null,
      ups: null,
      kill_switch: null,
      recovering: false,
      alerts: null,
      on_duty: null
    };
  }
  return s.status;
}

function recomputeAlertCounts(alerts: readonly AlertRecord[]): AlertCountsState {
  const resolved = enumName(AlertStateSchema, AlertState.RESOLVED);
  const openState = enumName(AlertStateSchema, AlertState.OPEN);
  const sevCrit = enumName(AlertSeveritySchema, AlertSeverity.CRITICAL);
  const sevWarn = enumName(AlertSeveritySchema, AlertSeverity.WARNING);
  const sevInfo = enumName(AlertSeveritySchema, AlertSeverity.INFO);
  const c: AlertCountsState = { open: 0, critical: 0, warning: 0, info: 0, unacknowledged: 0 };
  for (const a of alerts) {
    if (a.state === resolved) continue;
    c.open++;
    if (a.severity === sevCrit) c.critical++;
    else if (a.severity === sevWarn) c.warning++;
    else if (a.severity === sevInfo) c.info++;
    if (a.state === openState) c.unacknowledged++;
  }
  return c;
}

function applyAlertCounts(s: HubState, counts: AlertCounts | undefined): void {
  const st = ensureHubStatus(s);
  st.alerts = counts ? alertCountsFromProto(counts) : recomputeAlertCounts(s.open_alerts);
}

function upsertById<T extends { id: string }>(list: T[], rec: T): T[] {
  const idx = list.findIndex((item) => item.id === rec.id);
  if (idx >= 0) {
    list[idx] = rec;
    return list;
  }
  list.push(rec);
  return list;
}

function upsertTestRecord(list: TestRecord[], p: TestPayload): TestRecord[] {
  const rec: TestRecord = {
    test_id: p.testId,
    kind: p.kind,
    subject_id: p.subjectId,
    result: testResultFromProto(p.result)
  };
  const idx = list.findIndex((t) => t.test_id === rec.test_id);
  if (idx >= 0) {
    list[idx] = rec;
    return list;
  }
  list.push(rec);
  return list;
}

function isTwoPersonPendingState(state: string): boolean {
  return (
    state === enumName(TwoPersonStateSchema, TwoPersonState.PENDING) ||
    state === enumName(TwoPersonStateSchema, TwoPersonState.SOLO_DELAYED)
  );
}

function applyHandoverEvent(s: HubState, p: HandoverPayload, completed: boolean): void {
  const hid = p.handoverId;
  let idx = s.handovers.findIndex((h) => h.handover_id === hid);
  if (idx < 0) {
    s.handovers.push({
      handover_id: hid,
      member_id: p.memberId,
      open_items: p.openItems,
      completed,
      items: []
    });
    idx = s.handovers.length - 1;
  } else {
    if (p.memberId !== '') s.handovers[idx].member_id = p.memberId;
    s.handovers[idx].open_items = p.openItems;
    if (completed) s.handovers[idx].completed = true;
  }
  if (p.item) {
    const rec = handoverItemFromProto(p.item);
    s.handovers[idx].items = upsertById(s.handovers[idx].items, rec);
  }
}

function reduceHubSnapshot(prev: HubState, snap: Snapshot | undefined): HubState {
  if (!snap || !checkTopicMatch(prev.topic, snap.topic, 'hub')) {
    const next = cloneState(prev);
    next.last_outcome = 'ignored_topic';
    return next;
  }
  if (snap.state.case !== 'hub' || !snap.state.value) {
    const next = cloneState(prev);
    next.last_outcome = 'ignored';
    return next;
  }
  const data = snap.state.value;
  const status = hubStatusFromProto(data.status);
  const nodes = data.nodes.map((n) => buildNodeFromProto(n));
  return {
    ...newHubState(),
    ...resetForSnapshot(snap.topic, Number(snap.seq)),
    status,
    header_indicator: deriveHeaderIndicator(status),
    open_alerts: data.openAlerts.map((a) => alertFromProto(a)),
    on_duty: onDutyNowFromProto(data.onDuty),
    nodes,
    nodes_count: nodes.length,
    pending_two_person: data.pendingTwoPerson.map((tp) => twoPersonFromProto(tp))
  };
}

function reduceHubEvent(prev: HubState, ev: StreamEvent): HubState {
  const next = cloneState(prev);
  if (!eventGate(next, ev, 'hub')) {
    return next;
  }

  switch (ev.payload.case) {
    case 'hubProfile':
      if (ev.payload.value.profile) {
        ensureHubStatus(next).profile = hubProfileFromProto(ev.payload.value.profile);
      }
      next.last_outcome = 'applied';
      break;

    case 'hubGuard': {
      const p = ev.payload.value;
      next.guards[p.guard] = {
        guard: p.guard,
        level: p.level,
        detail: p.detail
      };
      next.last_outcome = 'applied';
      break;
    }

    case 'hubWindow': {
      const p = ev.payload.value;
      const st = ensureHubStatus(next);
      if (p.window) {
        st.window = windowStatusFromProto(p.window);
      }
      if (st.window) {
        if (p.manualBy !== '') st.window.manual_by = p.manualBy;
        if (p.manualAt !== undefined) st.window.manual_at = Number(p.manualAt);
      }
      next.header_indicator = deriveHeaderIndicator(next.status);
      next.last_outcome = 'applied';
      break;
    }

    case 'nodeState': {
      const n = ev.payload.value.node;
      if (n) {
        next.nodes = upsertById(next.nodes, buildNodeFromProto(n));
        next.nodes_count = next.nodes.length;
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'nodesChanged':
      next.nodes_count = ev.payload.value.count;
      next.last_outcome = 'applied';
      break;

    case 'scheduleMissed': {
      const j = ev.payload.value.job;
      if (j) {
        const rec: MissedJobRefState = {
          job: j.job,
          due_at: Number(j.dueAt),
          reason: j.reason
        };
        const idx = next.missed_schedules.findIndex(
          (m) => m.job === rec.job && m.due_at === rec.due_at
        );
        if (idx >= 0) next.missed_schedules[idx] = rec;
        else next.missed_schedules.push(rec);
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'alertRaised':
    case 'alertAcked':
    case 'alertAssigned': {
      const p = ev.payload.value;
      if (p.alert) {
        next.open_alerts = upsertById(next.open_alerts, alertFromProto(p.alert));
      }
      applyAlertCounts(next, p.openCounts);
      next.last_outcome = 'applied';
      break;
    }

    case 'alertResolved':
    case 'alertCleared': {
      const p = ev.payload.value;
      if (p.alert) {
        next.open_alerts = next.open_alerts.filter((a) => a.id !== p.alert!.id);
      }
      applyAlertCounts(next, p.openCounts);
      next.last_outcome = 'applied';
      break;
    }

    case 'ondutyChanged': {
      const od = onDutyNowFromProto(ev.payload.value.onDuty);
      next.on_duty = od;
      ensureHubStatus(next).on_duty = cloneState(od);
      next.last_outcome = 'applied';
      break;
    }

    case 'memberProvisioned':
    case 'memberActivated':
    case 'memberDeactivated':
    case 'memberReactivated':
    case 'memberUpdated': {
      const m = memberFromProto(ev.payload.value.member);
      if (m) {
        next.members = upsertById(next.members, m);
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'roleGranted': {
      const grantProto = ev.payload.value.grant;
      if (grantProto) {
        const grant = roleGrantFromProto(grantProto);
        const key = roleGrantKey(grant);
        const idx = next.roles.findIndex((g) => roleGrantKey(g) === key);
        if (idx >= 0) next.roles[idx] = grant;
        else next.roles.push(grant);

        for (const m of next.members) {
          if (m.id === grant.member_id) {
            const mIdx = m.roles.findIndex((g) => roleGrantKey(g) === key);
            if (mIdx >= 0) m.roles[mIdx] = cloneState(grant);
            else m.roles.push(cloneState(grant));
          }
        }
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'roleRevoked': {
      const grantProto = ev.payload.value.grant;
      if (grantProto) {
        const grant = roleGrantFromProto(grantProto);
        const key = roleGrantKey(grant);
        next.roles = next.roles.filter((g) => roleGrantKey(g) !== key);
        for (const m of next.members) {
          if (m.id === grant.member_id) {
            m.roles = m.roles.filter((g) => roleGrantKey(g) !== key);
          }
        }
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'ownershipTransferStarted':
      next.ownership_transfer = ownershipTransferFromProto(ev.payload.value.transfer);
      next.last_outcome = 'applied';
      break;

    case 'ownershipTransferred': {
      const tr = ownershipTransferFromProto(ev.payload.value.transfer);
      next.ownership_transfer = tr;
      if (tr) {
        for (const m of next.members) {
          if (tr.to && m.id === tr.to.member_id) m.is_owner = true;
          else if (tr.from && m.id === tr.from.member_id) m.is_owner = false;
        }
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'handoverStarted':
    case 'handoverItemResolved':
      applyHandoverEvent(next, ev.payload.value, false);
      next.last_outcome = 'applied';
      break;

    case 'handoverCompleted':
      applyHandoverEvent(next, ev.payload.value, true);
      next.last_outcome = 'applied';
      break;

    case 'twopersonRequested':
      if (ev.payload.value.request) {
        next.pending_two_person = upsertById(
          next.pending_two_person,
          twoPersonFromProto(ev.payload.value.request)
        );
      }
      next.last_outcome = 'applied';
      break;

    case 'twopersonConfirmed':
      if (ev.payload.value.request) {
        const rec = twoPersonFromProto(ev.payload.value.request);
        if (isTwoPersonPendingState(rec.state)) {
          next.pending_two_person = upsertById(next.pending_two_person, rec);
        } else {
          next.pending_two_person = next.pending_two_person.filter((tp) => tp.id !== rec.id);
        }
      }
      next.last_outcome = 'applied';
      break;

    case 'twopersonCancelled':
    case 'twopersonExpired':
      if (ev.payload.value.request) {
        const id = ev.payload.value.request.id;
        next.pending_two_person = next.pending_two_person.filter((tp) => tp.id !== id);
      }
      next.last_outcome = 'applied';
      break;

    case 'windowChanged': {
      const p = ev.payload.value;
      const wc: WindowChangedRecord = {
        setting: p.setting
          ? {
              enabled: p.setting.enabled,
              start: p.setting.start,
              end: p.setting.end,
              days: [...p.setting.days],
              tz: p.setting.tz
            }
          : null,
        version: Number(p.version),
        by: p.by,
        derived_times: cloneStringMap(p.derivedTimes)
      };
      if (p.setting && next.status && next.status.window) {
        next.status.window.enabled = p.setting.enabled;
        next.status.window.start = p.setting.start;
        next.status.window.end = p.setting.end;
        next.status.window.days = [...p.setting.days];
        next.status.window.config_version = Number(p.version);
      }
      next.window_setting = wc;
      next.last_outcome = 'applied';
      break;
    }

    case 'storageStatus': {
      const p = ev.payload.value;
      next.storage = {
        archive_status: enumName(ArchiveRemoteStatusSchema, p.archiveStatus),
        last_push_at: optNum(p.lastPushAt),
        lag_seconds: optNum(p.lagSeconds),
        targets: p.targets.map((t) => backupTargetFromProto(t))
      };
      next.last_outcome = 'applied';
      break;
    }

    case 'testProgress':
    case 'testCompleted':
      next.tests = upsertTestRecord(next.tests, ev.payload.value);
      next.last_outcome = 'applied';
      break;

    case 'cloudrunnerChanged':
      if (ev.payload.value.runner) {
        next.cloud_runners = upsertById(
          next.cloud_runners,
          cloudRunnerFromProto(ev.payload.value.runner)
        );
      }
      next.last_outcome = 'applied';
      break;

    case 'settingChanged': {
      const p = ev.payload.value;
      const rec: SettingChangedRecord = {
        key: p.key,
        scope: enumName(SettingScopeSchema, p.scope),
        old_json: p.oldJson,
        new_json: p.newJson,
        version: Number(p.version),
        by: p.by
      };
      const idx = next.settings.findIndex((s) => s.key === rec.key && s.scope === rec.scope);
      if (idx >= 0) next.settings[idx] = rec;
      else next.settings.push(rec);
      next.last_outcome = 'applied';
      break;
    }

    case 'clientErrorsChanged':
      next.client_errors_count = ev.payload.value.count;
      next.last_outcome = 'applied';
      break;

    case 'privacyAcked': {
      const p = ev.payload.value;
      const rec: PrivacyAckRecord = {
        member_id: p.memberId,
        version: p.version,
        client: p.client,
        device_id: p.deviceId
      };
      const idx = next.recent_privacy_acks.findIndex((r) => r.member_id === rec.member_id);
      if (idx >= 0) next.recent_privacy_acks[idx] = rec;
      else next.recent_privacy_acks.push(rec);
      next.last_outcome = 'applied';
      break;
    }

    case 'signingWindowsProviderChanged':
      if (ev.payload.value.provider) {
        next.windows_signing_provider = windowsSigningProviderFromProto(ev.payload.value.provider);
      }
      next.last_outcome = 'applied';
      break;

    case 'signingWindowsTest': {
      const p = ev.payload.value;
      next.tests = upsertTestRecord(next.tests, p);
      if (next.windows_signing_provider && p.result) {
        next.windows_signing_provider.last_test = testResultFromProto(p.result);
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'developerAccountSaved':
    case 'developerAccountChecked':
    case 'developerAccountConfirmed':
      if (ev.payload.value.account) {
        next.developer_accounts = upsertById(
          next.developer_accounts,
          developerAccountFromProto(ev.payload.value.account)
        );
      }
      next.last_outcome = 'applied';
      break;

    case 'devinfoRemoteSaved':
    case 'devinfoDriftReported':
      if (ev.payload.value.remote) {
        next.devinfo_remote = devinfoRemoteFromProto(ev.payload.value.remote);
      }
      next.last_outcome = 'applied';
      break;

    case 'devinfoRemoteTested': {
      const p = ev.payload.value;
      next.tests = upsertTestRecord(next.tests, p);
      if (next.devinfo_remote && p.result) {
        next.devinfo_remote.last_test = testResultFromProto(p.result);
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'checklistStarted':
    case 'checklistStepUpdated':
    case 'checklistCompleted':
    case 'checklistCancelled':
      if (ev.payload.value.run) {
        next.checklists = upsertById(next.checklists, checklistRunFromProto(ev.payload.value.run));
      }
      next.last_outcome = 'applied';
      break;

    default:
      next.last_outcome = 'unknown_event';
  }

  return next;
}

export function reduceHub(prev: HubState, frame: ServerFrame | null | undefined): HubState {
  if (!frame) {
    const next = cloneState(prev);
    next.last_outcome = 'ignored';
    return next;
  }
  switch (frame.frame.case) {
    case 'snapshot':
      return reduceHubSnapshot(prev, frame.frame.value);
    case 'event':
      return reduceHubEvent(prev, frame.frame.value);
    case 'batch':
      if (frame.frame.value.events.length === 0) {
        const next = cloneState(prev);
        next.last_outcome = 'ignored';
        return next;
      }
      return reduceBatch(prev, frame.frame.value, reduceHubEvent);
    case 'resync': {
      const next = cloneState(prev);
      applyResyncFrame(next, frame.frame.value, 'hub');
      return next;
    }
    case 'hubStatus': {
      const next = cloneState(prev);
      next.status = hubStatusFromProto(frame.frame.value);
      next.header_indicator = deriveHeaderIndicator(next.status);
      if (next.status && next.status.on_duty) {
        next.on_duty = cloneState(next.status.on_duty);
      }
      next.last_outcome = 'hub_status';
      return next;
    }
    default: {
      const next = cloneState(prev);
      next.last_outcome = 'ignored';
      return next;
    }
  }
}
