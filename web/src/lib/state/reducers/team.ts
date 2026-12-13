// Pure reducer for topic `team` (matches `backend/internal/stream/reducers/team.go`).

import type { Event as StreamEvent, ServerFrame, Snapshot } from '$lib/gen/guildhall/v1/stream_pb';
import { applyResyncFrame, checkTopicMatch, eventGate, reduceBatch, resetForSnapshot } from './protocol';
import { cloneState, type BaseState } from './types';

export interface TeamState extends BaseState {
  date: string;
  member_ids: string[];
  active_now: number;
  turns_today: number;
  jobs_today: number;
  needs_refresh: boolean;
}

export function newTeamState(): TeamState {
  return {
    topic: 'team',
    last_seq: 0,
    has_snapshot: false,
    needs_resync: false,
    resync_reason: '',
    resync_from_seq: 0,
    last_outcome: '',
    date: '',
    member_ids: [],
    active_now: 0,
    turns_today: 0,
    jobs_today: 0,
    needs_refresh: false
  };
}

function reduceTeamSnapshot(prev: TeamState, snap: Snapshot | undefined): TeamState {
  if (!snap || !checkTopicMatch(prev.topic, snap.topic, 'team')) {
    const next = cloneState(prev);
    next.last_outcome = 'ignored_topic';
    return next;
  }
  if (snap.state.case !== 'team' || !snap.state.value) {
    const next = cloneState(prev);
    next.last_outcome = 'ignored';
    return next;
  }
  const data = snap.state.value;
  return {
    ...resetForSnapshot(snap.topic, Number(snap.seq)),
    date: data.date,
    member_ids: [...data.memberIds],
    active_now: data.activeNow,
    turns_today: data.turnsToday,
    jobs_today: data.jobsToday,
    needs_refresh: false
  };
}

function reduceTeamEvent(prev: TeamState, ev: StreamEvent): TeamState {
  const next = cloneState(prev);
  if (!eventGate(next, ev, 'team')) {
    return next;
  }

  switch (ev.payload.case) {
    case 'teamChanged':
      if (ev.payload.value.date !== '') {
        next.date = ev.payload.value.date;
      }
      next.needs_refresh = true;
      next.last_outcome = 'applied';
      break;
    default:
      next.last_outcome = 'unknown_event';
  }
  return next;
}

export function reduceTeam(prev: TeamState, frame: ServerFrame | null | undefined): TeamState {
  if (!frame) {
    const next = cloneState(prev);
    next.last_outcome = 'ignored';
    return next;
  }
  switch (frame.frame.case) {
    case 'snapshot':
      return reduceTeamSnapshot(prev, frame.frame.value);
    case 'event':
      return reduceTeamEvent(prev, frame.frame.value);
    case 'batch':
      if (frame.frame.value.events.length === 0) {
        const next = cloneState(prev);
        next.last_outcome = 'ignored';
        return next;
      }
      return reduceBatch(prev, frame.frame.value, reduceTeamEvent);
    case 'resync': {
      const next = cloneState(prev);
      applyResyncFrame(next, frame.frame.value, 'team');
      return next;
    }
    default: {
      const next = cloneState(prev);
      next.last_outcome = 'ignored';
      return next;
    }
  }
}
