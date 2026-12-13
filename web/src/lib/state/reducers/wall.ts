// Pure reducer for topic `wall` (matches `backend/internal/stream/reducers/wall.go`).
// R51 & Dev Plan §0.2 item 27: `WALL_MODE_FULL` is default; summary & ambient strip recent
// thread text and build log tails; ambient hides thread titles.

import { WallMode, WallModeSchema, type WallSnapshot } from '$lib/gen/guildhall/v1/wall_pb';
import type { Event as StreamEvent, ServerFrame, Snapshot } from '$lib/gen/guildhall/v1/stream_pb';
import { applyResyncFrame, checkTopicMatch, eventGate, reduceBatch, resetForSnapshot } from './protocol';
import {
  cloneState,
  enumName,
  optNum,
  type BaseState,
  type WallProjectState,
  type WallQueueState,
  type WallThreadState
} from './types';

export interface WallState extends BaseState {
  mode: string;
  scope: string;
  threads: WallThreadState[];
  queue: WallQueueState | null;
  projects: WallProjectState[];
  generated_at: number;
  language: string;
}

export function newWallState(): WallState {
  return {
    topic: 'wall',
    last_seq: 0,
    has_snapshot: false,
    needs_resync: false,
    resync_reason: '',
    resync_from_seq: 0,
    last_outcome: '',
    mode: '',
    scope: '',
    threads: [],
    queue: null,
    projects: [],
    generated_at: 0,
    language: ''
  };
}

function applyWallPayload(s: WallState, data: WallSnapshot | undefined): void {
  if (!data) return;
  let mode = data.mode;
  if (mode === WallMode.UNSPECIFIED) {
    mode = WallMode.FULL;
  }
  const isFull = mode === WallMode.FULL;
  const isAmbient = mode === WallMode.AMBIENT;

  s.mode = enumName(WallModeSchema, mode);
  s.scope = data.scope;
  s.generated_at = Number(data.generatedAt);
  s.language = data.language;

  s.threads = data.threads.map((t) => ({
    thread_id: t.threadId,
    project_id: t.projectId,
    title: isAmbient ? '' : t.title,
    status: t.status,
    active_member_names: [...t.activeMemberNames],
    recent: isFull
      ? t.recent.map((l) => ({
          sender_name: l.senderName,
          text: l.text,
          at: Number(l.at),
          is_agent: l.isAgent
        }))
      : [],
    updated_at: Number(t.updatedAt)
  }));

  if (data.queue) {
    const q = data.queue;
    s.queue = {
      length: q.length,
      running_job_id: q.runningJobId,
      running_title: q.runningTitle,
      running_route_label: q.runningRouteLabel,
      log_tail: isFull ? [...q.logTail] : [],
      heavy_window_start: q.heavyWindowStart,
      heavy_window_end: q.heavyWindowEnd,
      heavy_window_active: q.heavyWindowActive,
      run_now_by_name: q.runNowByName,
      run_now_at: optNum(q.runNowAt)
    };
  } else {
    s.queue = null;
  }

  s.projects = data.projects.map((p) => ({
    project_id: p.projectId,
    name: p.name,
    stage: p.stage,
    open_threads: p.openThreads,
    running_turns: p.runningTurns
  }));
}

function reduceWallSnapshot(prev: WallState, snap: Snapshot | undefined): WallState {
  if (!snap || !checkTopicMatch(prev.topic, snap.topic, 'wall')) {
    const next = cloneState(prev);
    next.last_outcome = 'ignored_topic';
    return next;
  }
  if (snap.state.case !== 'wall' || !snap.state.value) {
    const next = cloneState(prev);
    next.last_outcome = 'ignored';
    return next;
  }
  const next: WallState = {
    ...newWallState(),
    ...resetForSnapshot(snap.topic, Number(snap.seq))
  };
  applyWallPayload(next, snap.state.value);
  return next;
}

function reduceWallEvent(prev: WallState, ev: StreamEvent): WallState {
  const next = cloneState(prev);
  if (!eventGate(next, ev, 'wall')) {
    return next;
  }
  switch (ev.payload.case) {
    case 'wallUpdated':
      applyWallPayload(next, ev.payload.value);
      next.last_outcome = 'applied';
      break;
    default:
      next.last_outcome = 'unknown_event';
  }
  return next;
}

export function reduceWall(prev: WallState, frame: ServerFrame | null | undefined): WallState {
  if (!frame) {
    const next = cloneState(prev);
    next.last_outcome = 'ignored';
    return next;
  }
  switch (frame.frame.case) {
    case 'snapshot':
      return reduceWallSnapshot(prev, frame.frame.value);
    case 'event':
      return reduceWallEvent(prev, frame.frame.value);
    case 'batch':
      if (frame.frame.value.events.length === 0) {
        const next = cloneState(prev);
        next.last_outcome = 'ignored';
        return next;
      }
      return reduceBatch(prev, frame.frame.value, reduceWallEvent);
    case 'resync': {
      const next = cloneState(prev);
      applyResyncFrame(next, frame.frame.value, 'wall');
      return next;
    }
    default: {
      const next = cloneState(prev);
      next.last_outcome = 'ignored';
      return next;
    }
  }
}
