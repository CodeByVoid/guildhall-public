// Lightweight HubStatus projection shared by `hubStatusStore` (shell) and `reducers/hub.ts`
// without importing `stream_pb.ts` into the initial shell bundle.

import type { DescEnum } from '@bufbuild/protobuf';
import type { AlertCounts } from '$lib/gen/guildhall/v1/alerts_pb';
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
import type { OnDutyNow } from '$lib/gen/guildhall/v1/onduty_pb';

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

function enumStr(schema: DescEnum, value: number): string {
  const entry = schema.value[value];
  return entry ? entry.name : String(value);
}

function optInt(v: bigint | number | undefined | null): number | null {
  return v === undefined || v === null ? null : Number(v);
}

function compareStrings(a: string, b: string): number {
  return a < b ? -1 : a > b ? 1 : 0;
}

export const DEGRADED_KIND_NAMES = {
  UNSPECIFIED: enumStr(DegradedKindSchema, DegradedKind.UNSPECIFIED),
  HUB_UNREACHABLE: enumStr(DegradedKindSchema, DegradedKind.HUB_UNREACHABLE),
  ON_BATTERY: enumStr(DegradedKindSchema, DegradedKind.ON_BATTERY),
  MEMORY_PRESSURE: enumStr(DegradedKindSchema, DegradedKind.MEMORY_PRESSURE),
  DISK_LOW: enumStr(DegradedKindSchema, DegradedKind.DISK_LOW),
  QUEUE_PAUSED: enumStr(DegradedKindSchema, DegradedKind.QUEUE_PAUSED),
  WINDOW_ACTIVE: enumStr(DegradedKindSchema, DegradedKind.WINDOW_ACTIVE)
} as const;

export function degradedPriority(kind: string): number {
  switch (kind) {
    case DEGRADED_KIND_NAMES.HUB_UNREACHABLE:
      return 1;
    case DEGRADED_KIND_NAMES.ON_BATTERY:
      return 2;
    case DEGRADED_KIND_NAMES.MEMORY_PRESSURE:
      return 3;
    case DEGRADED_KIND_NAMES.DISK_LOW:
      return 4;
    case DEGRADED_KIND_NAMES.QUEUE_PAUSED:
      return 5;
    case DEGRADED_KIND_NAMES.WINDOW_ACTIVE:
      return 6;
    default:
      return 99;
  }
}

export function sortDegradedKinds(kinds: readonly string[]): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const k of kinds) {
    if (k === '' || k === DEGRADED_KIND_NAMES.UNSPECIFIED || seen.has(k)) continue;
    seen.add(k);
    out.push(k);
  }
  out.sort((a, b) => {
    const pa = degradedPriority(a);
    const pb = degradedPriority(b);
    if (pa !== pb) return pa - pb;
    return compareStrings(a, b);
  });
  return out;
}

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
    name: enumStr(ProfileNameSchema, p.name),
    memory_bytes: Number(p.memoryBytes),
    disk_class: p.diskClass,
    forced: p.forced,
    restart_needed: p.restartNeeded,
    display_name: p.displayName,
    display_key: p.displayKey,
    detected: enumStr(ProfileNameSchema, p.detected)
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
    manual_at: optInt(w.manualAt),
    start: w.start,
    end: w.end,
    days: [...w.days],
    next_start_at: optInt(w.nextStartAt),
    next_end_at: optInt(w.nextEndAt),
    state: enumStr(WindowStateSchema, w.state),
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
      kind: enumStr(DegradedKindSchema, d.kind),
      since: Number(d.since),
      expected_until: optInt(d.expectedUntil),
      expected_duration_s: optInt(d.expectedDurationS),
      params: { ...d.params }
    })),
    affects_me: hs.affectsMe.map((a) => enumStr(DegradedKindSchema, a)),
    memory: hs.memory
      ? {
          pressure: enumStr(MemoryPressureSchema, hs.memory.pressure),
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
          paused_at: optInt(hs.queue.pausedAt),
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
          state: enumStr(UpsStateSchema, hs.ups.state)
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
