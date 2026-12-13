// Pure reducer for topic `me` (matches `backend/internal/stream/reducers/me.go`).

import type { PrivacyState } from '$lib/gen/guildhall/v1/common_pb';
import {
  NotificationState,
  NotificationStateSchema,
  type Notification
} from '$lib/gen/guildhall/v1/notification_pb';
import { SettingScopeSchema, type Setting } from '$lib/gen/guildhall/v1/settings_pb';
import type { Event as StreamEvent, ServerFrame, Snapshot } from '$lib/gen/guildhall/v1/stream_pb';
import { applyResyncFrame, checkTopicMatch, eventGate, reduceBatch, resetForSnapshot } from './protocol';
import {
  applyBuildJobPayload,
  applyBuildJobRouted,
  buildJobFromProto,
  cloneBoolMap,
  cloneState,
  cloneStringMap,
  enumName,
  findBuildJob,
  memberFromProto,
  optNum,
  ownershipTransferFromProto,
  roleGrantFromProto,
  roleGrantKey,
  signOffFromProto,
  threadFromProto,
  upsertBuildJob,
  upsertSignOff,
  upsertThreadRecord,
  type AlertRoutedRecord,
  type BaseState,
  type BuildJobRecord,
  type MemberRecord,
  type NotificationRecord,
  type OwnershipTransferRecord,
  type PrivacyRecord,
  type SettingRecord,
  type SignOffRequestRecord,
  type ThreadRecord
} from './types';

export interface MeState extends BaseState {
  member: MemberRecord | null;
  notifications: NotificationRecord[];
  unread: number;
  my_jobs: BuildJobRecord[];
  my_threads: ThreadRecord[];
  settings: SettingRecord[];
  privacy: PrivacyRecord | null;
  signoff_cards: SignOffRequestRecord[];
  pending_transfer: OwnershipTransferRecord | null;
  feature_flags: Record<string, boolean>;
  routed_alerts: AlertRoutedRecord[];
  diagnostics_count: number;
  needs_member_refresh: boolean;
}

export function newMeState(): MeState {
  return {
    topic: 'me',
    last_seq: 0,
    has_snapshot: false,
    needs_resync: false,
    resync_reason: '',
    resync_from_seq: 0,
    last_outcome: '',
    member: null,
    notifications: [],
    unread: 0,
    my_jobs: [],
    my_threads: [],
    settings: [],
    privacy: null,
    signoff_cards: [],
    pending_transfer: null,
    feature_flags: {},
    routed_alerts: [],
    diagnostics_count: 0,
    needs_member_refresh: false
  };
}

function notificationFromProto(n: Notification): NotificationRecord {
  return {
    id: n.id,
    kind: n.kind,
    ref: n.ref,
    state: enumName(NotificationStateSchema, n.state),
    held_until: optNum(n.heldUntil),
    at: Number(n.at),
    title_key: n.titleKey,
    params: cloneStringMap(n.params),
    link: n.link
  };
}

function settingFromProto(st: Setting): SettingRecord {
  return {
    key: st.key,
    scope: enumName(SettingScopeSchema, st.scope),
    value_json: st.valueJson,
    default_json: st.defaultJson,
    is_set: st.isSet,
    version: Number(st.version),
    updated_by: st.updatedBy,
    updated_at: optNum(st.updatedAt),
    edit_role: st.editRole
  };
}

function privacyFromProto(p: PrivacyState | undefined): PrivacyRecord | null {
  if (!p) return null;
  return {
    current_version: p.currentVersion,
    acked_version: p.ackedVersion,
    needs_ack: p.ackedVersion < p.currentVersion
  };
}

function upsertNotification(s: MeState, rec: NotificationRecord): void {
  const unreadState = enumName(NotificationStateSchema, NotificationState.UNREAD);
  const idx = s.notifications.findIndex((n) => n.id === rec.id);
  if (idx >= 0) {
    const wasUnread = s.notifications[idx].state === unreadState;
    const isUnread = rec.state === unreadState;
    s.notifications[idx] = rec;
    if (wasUnread && !isUnread && s.unread > 0) {
      s.unread--;
    } else if (!wasUnread && isUnread) {
      s.unread++;
    }
    return;
  }
  s.notifications.push(rec);
  if (rec.state === unreadState) {
    s.unread++;
  }
}

function reduceMeSnapshot(prev: MeState, snap: Snapshot | undefined): MeState {
  if (!snap || !checkTopicMatch(prev.topic, snap.topic, 'me')) {
    const next = cloneState(prev);
    next.last_outcome = 'ignored_topic';
    return next;
  }
  if (snap.state.case !== 'me' || !snap.state.value) {
    const next = cloneState(prev);
    next.last_outcome = 'ignored';
    return next;
  }
  const data = snap.state.value;
  return {
    ...newMeState(),
    ...resetForSnapshot(snap.topic, Number(snap.seq)),
    member: memberFromProto(data.member),
    notifications: data.notifications.map((n) => notificationFromProto(n)),
    unread: data.unread,
    my_jobs: data.myJobs.map((j) => buildJobFromProto(j)),
    settings: data.settings.map((st) => settingFromProto(st)),
    privacy: privacyFromProto(data.privacy),
    signoff_cards: data.signoffCards.map((c) => signOffFromProto(c)),
    pending_transfer: ownershipTransferFromProto(data.pendingTransfer)
  };
}

function reduceMeEvent(prev: MeState, ev: StreamEvent): MeState {
  const next = cloneState(prev);
  if (!eventGate(next, ev, 'me')) {
    return next;
  }

  switch (ev.payload.case) {
    case 'privacyNoticePublished': {
      const p = ev.payload.value;
      if (!next.privacy) {
        next.privacy = { current_version: 0, acked_version: 0, needs_ack: false };
      }
      next.privacy.current_version = p.version;
      next.privacy.needs_ack = next.privacy.acked_version < next.privacy.current_version;
      next.last_outcome = 'applied';
      break;
    }

    case 'privacyAcked': {
      const p = ev.payload.value;
      if (!next.member || p.memberId === '' || p.memberId === next.member.id) {
        if (!next.privacy) {
          next.privacy = { current_version: 0, acked_version: 0, needs_ack: false };
        }
        if (p.version > next.privacy.acked_version) {
          next.privacy.acked_version = p.version;
        }
        next.privacy.needs_ack = next.privacy.acked_version < next.privacy.current_version;
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'alertRouted': {
      const p = ev.payload.value;
      const rec: AlertRoutedRecord = {
        alert_id: p.alertId,
        escalation_level: p.escalationLevel
      };
      const idx = next.routed_alerts.findIndex((a) => a.alert_id === rec.alert_id);
      if (idx >= 0) next.routed_alerts[idx] = rec;
      else next.routed_alerts.push(rec);
      next.last_outcome = 'applied';
      break;
    }

    case 'diagnosticsChanged':
      next.diagnostics_count = ev.payload.value.count;
      next.last_outcome = 'applied';
      break;

    case 'signingCard':
    case 'releaseSignoffRequested':
    case 'releaseSignoffUpdated':
      if (ev.payload.value.request) {
        upsertSignOff(next.signoff_cards, signOffFromProto(ev.payload.value.request));
      }
      next.last_outcome = 'applied';
      break;

    case 'notificationAdded':
    case 'notificationUpdated':
      if (ev.payload.value.notification) {
        upsertNotification(next, notificationFromProto(ev.payload.value.notification));
      }
      next.last_outcome = 'applied';
      break;

    case 'flagsChanged':
      next.feature_flags = cloneBoolMap(ev.payload.value.flags);
      next.last_outcome = 'applied';
      break;

    case 'roleGranted': {
      const grantProto = ev.payload.value.grant;
      if (grantProto) {
        const grant = roleGrantFromProto(grantProto);
        if (next.member) {
          const key = roleGrantKey(grant);
          const idx = next.member.roles.findIndex((g) => roleGrantKey(g) === key);
          if (idx >= 0) next.member.roles[idx] = grant;
          else next.member.roles.push(grant);
        }
        next.needs_member_refresh = true;
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'roleRevoked': {
      const grantProto = ev.payload.value.grant;
      if (grantProto) {
        const key = roleGrantKey(roleGrantFromProto(grantProto));
        if (next.member) {
          next.member.roles = next.member.roles.filter((g) => roleGrantKey(g) !== key);
        }
        next.needs_member_refresh = true;
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'ownershipTransferStarted':
      next.pending_transfer = ownershipTransferFromProto(ev.payload.value.transfer);
      next.last_outcome = 'applied';
      break;

    case 'ownershipTransferred': {
      const tr = ownershipTransferFromProto(ev.payload.value.transfer);
      next.pending_transfer = tr;
      if (next.member && tr) {
        if (tr.to && tr.to.member_id === next.member.id) {
          next.member.is_owner = true;
        } else if (tr.from && tr.from.member_id === next.member.id) {
          next.member.is_owner = false;
        }
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'settingChanged': {
      const sc = ev.payload.value;
      const at = Number(ev.at);
      const scope = enumName(SettingScopeSchema, sc.scope);
      const idx = next.settings.findIndex((s) => s.key === sc.key && s.scope === scope);
      if (idx >= 0) {
        next.settings[idx].value_json = sc.newJson;
        next.settings[idx].is_set = true;
        next.settings[idx].version = Number(sc.version);
        next.settings[idx].updated_by = sc.by;
        next.settings[idx].updated_at = at;
      } else {
        next.settings.push({
          key: sc.key,
          scope,
          value_json: sc.newJson,
          default_json: '',
          is_set: true,
          version: Number(sc.version),
          updated_by: sc.by,
          updated_at: at,
          edit_role: ''
        });
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'buildJobQueued': {
      const p = ev.payload.value;
      const existing = p.job ? findBuildJob(next.my_jobs, p.job.id) : null;
      next.my_jobs = upsertBuildJob(next.my_jobs, applyBuildJobPayload(existing, p, 'build.job.queued'));
      next.last_outcome = 'applied';
      break;
    }

    case 'buildJobPosition': {
      const p = ev.payload.value;
      const existing = p.job ? findBuildJob(next.my_jobs, p.job.id) : null;
      next.my_jobs = upsertBuildJob(next.my_jobs, applyBuildJobPayload(existing, p, 'build.job.position'));
      next.last_outcome = 'applied';
      break;
    }

    case 'buildJobStarted': {
      const p = ev.payload.value;
      const existing = p.job ? findBuildJob(next.my_jobs, p.job.id) : null;
      next.my_jobs = upsertBuildJob(next.my_jobs, applyBuildJobPayload(existing, p, 'build.job.started'));
      next.last_outcome = 'applied';
      break;
    }

    case 'buildJobProgress': {
      const p = ev.payload.value;
      const existing = p.job ? findBuildJob(next.my_jobs, p.job.id) : null;
      next.my_jobs = upsertBuildJob(next.my_jobs, applyBuildJobPayload(existing, p, 'build.job.progress'));
      next.last_outcome = 'applied';
      break;
    }

    case 'buildJobEnded': {
      const p = ev.payload.value;
      const existing = p.job ? findBuildJob(next.my_jobs, p.job.id) : null;
      next.my_jobs = upsertBuildJob(next.my_jobs, applyBuildJobPayload(existing, p, 'build.job.ended'));
      next.last_outcome = 'applied';
      break;
    }

    case 'buildJobRouted': {
      const p = ev.payload.value;
      const j = findBuildJob(next.my_jobs, p.jobId);
      if (j) {
        applyBuildJobRouted(j, p);
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'threadUpdated': {
      const tr = threadFromProto(ev.payload.value.thread);
      if (tr) {
        next.my_threads = upsertThreadRecord(next.my_threads, tr);
      }
      next.last_outcome = 'applied';
      break;
    }

    default:
      next.last_outcome = 'unknown_event';
  }

  return next;
}

export function reduceMe(prev: MeState, frame: ServerFrame | null | undefined): MeState {
  if (!frame) {
    const next = cloneState(prev);
    next.last_outcome = 'ignored';
    return next;
  }
  switch (frame.frame.case) {
    case 'snapshot':
      return reduceMeSnapshot(prev, frame.frame.value);
    case 'event':
      return reduceMeEvent(prev, frame.frame.value);
    case 'batch':
      if (frame.frame.value.events.length === 0) {
        const next = cloneState(prev);
        next.last_outcome = 'ignored';
        return next;
      }
      return reduceBatch(prev, frame.frame.value, reduceMeEvent);
    case 'resync': {
      const next = cloneState(prev);
      applyResyncFrame(next, frame.frame.value, 'me');
      return next;
    }
    default: {
      const next = cloneState(prev);
      next.last_outcome = 'ignored';
      return next;
    }
  }
}
