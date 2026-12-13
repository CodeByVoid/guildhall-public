// Pure reducer for topic `job:<id>` (matches `backend/internal/stream/reducers/job.go`).

import type { Event as StreamEvent, ServerFrame, Snapshot } from '$lib/gen/guildhall/v1/stream_pb';
import { applyResyncFrame, checkTopicMatch, eventGate, reduceBatch, resetForSnapshot } from './protocol';
import {
  applyBuildJobPayload,
  applyBuildJobRouted,
  base64ToBytes,
  buildJobFromProto,
  bytesToBase64,
  cloneState,
  concatBytes,
  type BaseState,
  type BuildJobRecord
} from './types';

export interface JobState extends BaseState {
  job: BuildJobRecord | null;
  log_tail_base64: string;
  log_offset: number;
  log_next_offset: number;
}

export function newJobState(topic: string): JobState {
  return {
    topic,
    last_seq: 0,
    has_snapshot: false,
    needs_resync: false,
    resync_reason: '',
    resync_from_seq: 0,
    last_outcome: '',
    job: null,
    log_tail_base64: '',
    log_offset: 0,
    log_next_offset: 0
  };
}

function reduceJobSnapshot(prev: JobState, snap: Snapshot | undefined): JobState {
  if (!snap || !checkTopicMatch(prev.topic, snap.topic, 'job')) {
    const next = cloneState(prev);
    next.last_outcome = 'ignored_topic';
    return next;
  }
  if (snap.state.case !== 'job' || !snap.state.value) {
    const next = cloneState(prev);
    next.last_outcome = 'ignored';
    return next;
  }
  const data = snap.state.value;
  const raw = data.logTail;
  const logOffset = Number(data.logOffset);
  return {
    ...resetForSnapshot(snap.topic, Number(snap.seq)),
    job: data.job ? buildJobFromProto(data.job) : null,
    log_tail_base64: bytesToBase64(raw),
    log_offset: logOffset,
    log_next_offset: logOffset + raw.length
  };
}

function reduceJobEvent(prev: JobState, ev: StreamEvent): JobState {
  const next = cloneState(prev);
  if (!eventGate(next, ev, 'job')) {
    return next;
  }

  switch (ev.payload.case) {
    case 'jobLog': {
      const p = ev.payload.value;
      const chunk = p.data;
      const offset = Number(p.offset);
      let existing = base64ToBytes(next.log_tail_base64);
      if (existing.length === 0 && next.log_next_offset === 0) {
        next.log_offset = offset;
        existing = concatBytes(existing, chunk);
        next.log_next_offset = offset + chunk.length;
      } else if (offset === next.log_next_offset) {
        existing = concatBytes(existing, chunk);
        next.log_next_offset = offset + chunk.length;
      } else if (offset < next.log_next_offset) {
        const overlap = next.log_next_offset - offset;
        if (overlap < chunk.length) {
          existing = concatBytes(existing, chunk.subarray(overlap));
          next.log_next_offset = offset + chunk.length;
        }
      } else {
        existing = concatBytes(existing, chunk);
        next.log_next_offset = offset + chunk.length;
      }
      next.log_tail_base64 = bytesToBase64(existing);
      next.last_outcome = 'applied';
      break;
    }

    case 'buildJobQueued':
      next.job = applyBuildJobPayload(next.job, ev.payload.value, 'build.job.queued');
      next.last_outcome = 'applied';
      break;

    case 'buildJobPosition':
      next.job = applyBuildJobPayload(next.job, ev.payload.value, 'build.job.position');
      next.last_outcome = 'applied';
      break;

    case 'buildJobStarted':
      next.job = applyBuildJobPayload(next.job, ev.payload.value, 'build.job.started');
      next.last_outcome = 'applied';
      break;

    case 'buildJobProgress':
      next.job = applyBuildJobPayload(next.job, ev.payload.value, 'build.job.progress');
      next.last_outcome = 'applied';
      break;

    case 'buildJobEnded':
      next.job = applyBuildJobPayload(next.job, ev.payload.value, 'build.job.ended');
      next.last_outcome = 'applied';
      break;

    case 'buildJobRouted':
      if (next.job) {
        applyBuildJobRouted(next.job, ev.payload.value);
      }
      next.last_outcome = 'applied';
      break;

    default:
      next.last_outcome = 'unknown_event';
  }

  return next;
}

export function reduceJob(prev: JobState, frame: ServerFrame | null | undefined): JobState {
  if (!frame) {
    const next = cloneState(prev);
    next.last_outcome = 'ignored';
    return next;
  }
  switch (frame.frame.case) {
    case 'snapshot':
      return reduceJobSnapshot(prev, frame.frame.value);
    case 'event':
      return reduceJobEvent(prev, frame.frame.value);
    case 'batch':
      if (frame.frame.value.events.length === 0) {
        const next = cloneState(prev);
        next.last_outcome = 'ignored';
        return next;
      }
      return reduceBatch(prev, frame.frame.value, reduceJobEvent);
    case 'resync': {
      const next = cloneState(prev);
      applyResyncFrame(next, frame.frame.value, 'job');
      return next;
    }
    default: {
      const next = cloneState(prev);
      next.last_outcome = 'ignored';
      return next;
    }
  }
}
