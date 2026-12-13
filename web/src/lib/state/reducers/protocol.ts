// Shared stream protocol sequencing, duplicate, gap, resync, and batch rules
// matching `backend/internal/stream/reducers/protocol.go` (Dev Plan §2.4, §2.5, ADR 0055).

import { fromJson, type JsonValue } from '@bufbuild/protobuf';
import {
  ServerFrameSchema,
  type Batch,
  type Event as StreamEvent,
  type Resync,
  type ServerFrame
} from '$lib/gen/guildhall/v1/stream_pb';
import { topicKindOf, type BaseState, type TopicKind } from './types';

export function checkTopicMatch(
  currentTopic: string,
  incomingTopic: string,
  kind: TopicKind
): boolean {
  if (incomingTopic === '') return false;
  const inKind = topicKindOf(incomingTopic);
  if (inKind !== kind) return false;
  if (currentTopic === '') return true;
  return currentTopic === incomingTopic;
}

export function eventGate(base: BaseState, ev: StreamEvent | undefined, kind: TopicKind): boolean {
  if (!ev || !checkTopicMatch(base.topic, ev.topic, kind)) {
    base.last_outcome = 'ignored_topic';
    return false;
  }
  const seq = Number(ev.seq);
  if (seq <= 0) {
    base.last_outcome = 'ignored';
    return false;
  }
  if (base.needs_resync && base.resync_reason !== 'gap') {
    base.last_outcome = 'awaiting_resync';
    return false;
  }
  if (seq <= base.last_seq) {
    base.last_outcome = 'duplicate';
    return false;
  }
  if (seq !== base.last_seq + 1) {
    base.needs_resync = true;
    base.resync_reason = 'gap';
    base.resync_from_seq = base.last_seq;
    base.last_outcome = 'gap';
    return false;
  }
  if (base.topic === '') {
    base.topic = ev.topic;
  }
  base.last_seq = seq;
  base.needs_resync = false;
  base.resync_reason = '';
  base.resync_from_seq = 0;
  return true;
}

export function applyResyncFrame(base: BaseState, r: Resync | undefined, kind: TopicKind): void {
  if (!r || !checkTopicMatch(base.topic, r.topic, kind)) {
    base.last_outcome = 'ignored_topic';
    return;
  }
  if (base.topic === '') {
    base.topic = r.topic;
  }
  base.needs_resync = true;
  base.resync_reason = r.reason || 'resync';
  base.resync_from_seq = 0;
  base.last_outcome = 'resync';
}

export function resetForSnapshot(topic: string, seq: number): BaseState {
  return {
    topic,
    last_seq: seq,
    has_snapshot: true,
    needs_resync: false,
    resync_reason: '',
    resync_from_seq: 0,
    last_outcome: 'snapshot'
  };
}

export function reduceBatch<S extends BaseState>(
  state: S,
  batch: Batch | undefined,
  applyOne: (cur: S, ev: StreamEvent) => S
): S {
  if (!batch || batch.events.length === 0) {
    return state;
  }
  let cur = state;
  for (const ev of batch.events) {
    cur = applyOne(cur, ev);
    if (cur.last_outcome === 'gap' || cur.last_outcome === 'awaiting_resync') {
      break;
    }
  }
  return cur;
}

/** Decode a proto3 JSON ServerFrame discarding unknown fields per Dev Plan §2.5. */
export function decodeServerFrameJson(raw: JsonValue): ServerFrame {
  return fromJson(ServerFrameSchema, raw, { ignoreUnknownFields: true });
}
