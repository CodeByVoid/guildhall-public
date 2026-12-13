// Pure reducer for topic `signing` (matches `backend/internal/stream/reducers/signing.go`).

import { AppPlatformSchema } from '$lib/gen/guildhall/v1/common_pb';
import {
  ExpiryLevelSchema,
  type CredentialExpiry,
  type DevinfoPin,
  type SigningEvent
} from '$lib/gen/guildhall/v1/signing_pb';
import type { Event as StreamEvent, ServerFrame, Snapshot } from '$lib/gen/guildhall/v1/stream_pb';
import { applyResyncFrame, checkTopicMatch, eventGate, reduceBatch, resetForSnapshot } from './protocol';
import {
  cloneState,
  enumName,
  memberRefFromProto,
  optNum,
  type BaseState,
  type CredentialExpiryRecord,
  type DevinfoPinRecord,
  type SigningEventRecord
} from './types';

export interface SigningState extends BaseState {
  pin: DevinfoPinRecord | null;
  expiries: CredentialExpiryRecord[];
  recent_events: SigningEventRecord[];
}

export function newSigningState(): SigningState {
  return {
    topic: 'signing',
    last_seq: 0,
    has_snapshot: false,
    needs_resync: false,
    resync_reason: '',
    resync_from_seq: 0,
    last_outcome: '',
    pin: null,
    expiries: [],
    recent_events: []
  };
}

function devinfoPinFromProto(p: DevinfoPin | undefined): DevinfoPinRecord | null {
  if (!p) return null;
  return {
    commit_sha: p.commitSha,
    pinned_by: memberRefFromProto(p.pinnedBy),
    pinned_at: Number(p.pinnedAt),
    verify_job_id: p.verifyJobId
  };
}

function credentialExpiryFromProto(c: CredentialExpiry): CredentialExpiryRecord {
  return {
    id: c.id,
    kind: c.kind,
    path: c.path,
    app_key: c.appKey,
    platform: enumName(AppPlatformSchema, c.platform),
    expires_at: optNum(c.expiresAt),
    level: enumName(ExpiryLevelSchema, c.level)
  };
}

function signingEventFromProto(e: SigningEvent): SigningEventRecord {
  return {
    id: e.id,
    job_id: e.jobId,
    initiator: memberRefFromProto(e.initiator),
    commit_sha: e.commitSha,
    files: [...e.files],
    purpose: e.purpose,
    result: e.result,
    at: Number(e.at)
  };
}

function reduceSigningSnapshot(prev: SigningState, snap: Snapshot | undefined): SigningState {
  if (!snap || !checkTopicMatch(prev.topic, snap.topic, 'signing')) {
    const next = cloneState(prev);
    next.last_outcome = 'ignored_topic';
    return next;
  }
  if (snap.state.case !== 'signing' || !snap.state.value) {
    const next = cloneState(prev);
    next.last_outcome = 'ignored';
    return next;
  }
  const data = snap.state.value;
  return {
    ...resetForSnapshot(snap.topic, Number(snap.seq)),
    pin: devinfoPinFromProto(data.pin),
    expiries: data.expiries.map((c) => credentialExpiryFromProto(c)),
    recent_events: data.recentEvents.map((e) => signingEventFromProto(e))
  };
}

function reduceSigningEvent(prev: SigningState, ev: StreamEvent): SigningState {
  const next = cloneState(prev);
  if (!eventGate(next, ev, 'signing')) {
    return next;
  }

  switch (ev.payload.case) {
    case 'signingEvent': {
      const e = ev.payload.value.event;
      if (e) {
        const rec = signingEventFromProto(e);
        const idx = next.recent_events.findIndex((item) => item.id === rec.id);
        if (idx >= 0) next.recent_events[idx] = rec;
        else next.recent_events.push(rec);
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'signingExpiryAlert': {
      const c = ev.payload.value.credential;
      if (c) {
        const rec = credentialExpiryFromProto(c);
        const idx = next.expiries.findIndex((item) => item.id === rec.id);
        if (idx >= 0) next.expiries[idx] = rec;
        else next.expiries.push(rec);
      }
      next.last_outcome = 'applied';
      break;
    }

    default:
      next.last_outcome = 'unknown_event';
  }
  return next;
}

export function reduceSigning(
  prev: SigningState,
  frame: ServerFrame | null | undefined
): SigningState {
  if (!frame) {
    const next = cloneState(prev);
    next.last_outcome = 'ignored';
    return next;
  }
  switch (frame.frame.case) {
    case 'snapshot':
      return reduceSigningSnapshot(prev, frame.frame.value);
    case 'event':
      return reduceSigningEvent(prev, frame.frame.value);
    case 'batch':
      if (frame.frame.value.events.length === 0) {
        const next = cloneState(prev);
        next.last_outcome = 'ignored';
        return next;
      }
      return reduceBatch(prev, frame.frame.value, reduceSigningEvent);
    case 'resync': {
      const next = cloneState(prev);
      applyResyncFrame(next, frame.frame.value, 'signing');
      return next;
    }
    default: {
      const next = cloneState(prev);
      next.last_outcome = 'ignored';
      return next;
    }
  }
}
