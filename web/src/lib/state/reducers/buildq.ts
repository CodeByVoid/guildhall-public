// Pure reducer for topic `buildq` (matches `backend/internal/stream/reducers/buildq.go`).

import { JobState, JobStateSchema } from '$lib/gen/guildhall/v1/build_pb';
import type { Event as StreamEvent, ServerFrame, Snapshot } from '$lib/gen/guildhall/v1/stream_pb';
import { applyResyncFrame, checkTopicMatch, eventGate, reduceBatch, resetForSnapshot } from './protocol';
import {
  applyBuildJobPayload,
  applyBuildJobRouted,
  buildJobFromProto,
  cloneState,
  enumName,
  findBuildJob,
  manualWindowFromProto,
  queueStatusFromProto,
  upsertBuildJob,
  type BaseState,
  type BuildJobRecord,
  type QueueStatusState
} from './types';

export interface BuildqState extends BaseState {
  jobs: BuildJobRecord[];
  status: QueueStatusState | null;
}

export function newBuildqState(): BuildqState {
  return {
    topic: 'buildq',
    last_seq: 0,
    has_snapshot: false,
    needs_resync: false,
    resync_reason: '',
    resync_from_seq: 0,
    last_outcome: '',
    jobs: [],
    status: null
  };
}

function countActiveQueuedJobs(jobs: readonly BuildJobRecord[]): number {
  const queued = enumName(JobStateSchema, JobState.QUEUED);
  const held = enumName(JobStateSchema, JobState.HELD);
  const preparing = enumName(JobStateSchema, JobState.PREPARING);
  let n = 0;
  for (const j of jobs) {
    if (j.state === queued || j.state === held || j.state === preparing) {
      n++;
    }
  }
  return n;
}

function ensureQueueStatus(s: BuildqState): QueueStatusState {
  if (!s.status) {
    s.status = {
      paused: false,
      paused_by: '',
      paused_at: null,
      length: 0,
      running_job_id: '',
      manual_window: null
    };
  }
  return s.status;
}

function reduceBuildqSnapshot(prev: BuildqState, snap: Snapshot | undefined): BuildqState {
  if (!snap || !checkTopicMatch(prev.topic, snap.topic, 'buildq')) {
    const next = cloneState(prev);
    next.last_outcome = 'ignored_topic';
    return next;
  }
  if (snap.state.case !== 'buildq' || !snap.state.value) {
    const next = cloneState(prev);
    next.last_outcome = 'ignored';
    return next;
  }
  const data = snap.state.value;
  return {
    ...resetForSnapshot(snap.topic, Number(snap.seq)),
    jobs: data.jobs.map((j) => buildJobFromProto(j)),
    status: queueStatusFromProto(data.status)
  };
}

function reduceBuildqEvent(prev: BuildqState, ev: StreamEvent): BuildqState {
  const next = cloneState(prev);
  if (!eventGate(next, ev, 'buildq')) {
    return next;
  }

  switch (ev.payload.case) {
    case 'buildqChanged': {
      const p = ev.payload.value;
      next.jobs = p.jobs.map((j) => buildJobFromProto(j));
      if (p.status) {
        next.status = queueStatusFromProto(p.status);
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'buildJobRouted': {
      const p = ev.payload.value;
      const j = findBuildJob(next.jobs, p.jobId);
      if (j) {
        applyBuildJobRouted(j, p);
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'buildJobManualWindow': {
      const p = ev.payload.value;
      const st = ensureQueueStatus(next);
      st.manual_window = manualWindowFromProto(p.manualWindow);
      next.last_outcome = 'applied';
      break;
    }

    case 'buildJobQueued': {
      const p = ev.payload.value;
      const existing = p.job ? findBuildJob(next.jobs, p.job.id) : null;
      const rec = applyBuildJobPayload(existing, p, 'build.job.queued');
      next.jobs = upsertBuildJob(next.jobs, rec);
      ensureQueueStatus(next).length = countActiveQueuedJobs(next.jobs);
      next.last_outcome = 'applied';
      break;
    }

    case 'buildJobPosition': {
      const p = ev.payload.value;
      const existing = p.job ? findBuildJob(next.jobs, p.job.id) : null;
      const rec = applyBuildJobPayload(existing, p, 'build.job.position');
      next.jobs = upsertBuildJob(next.jobs, rec);
      ensureQueueStatus(next).length = countActiveQueuedJobs(next.jobs);
      next.last_outcome = 'applied';
      break;
    }

    case 'buildJobStarted': {
      const p = ev.payload.value;
      const existing = p.job ? findBuildJob(next.jobs, p.job.id) : null;
      const rec = applyBuildJobPayload(existing, p, 'build.job.started');
      next.jobs = upsertBuildJob(next.jobs, rec);
      const st = ensureQueueStatus(next);
      st.running_job_id = rec.id;
      st.length = countActiveQueuedJobs(next.jobs);
      next.last_outcome = 'applied';
      break;
    }

    case 'buildJobProgress': {
      const p = ev.payload.value;
      const existing = p.job ? findBuildJob(next.jobs, p.job.id) : null;
      const rec = applyBuildJobPayload(existing, p, 'build.job.progress');
      next.jobs = upsertBuildJob(next.jobs, rec);
      next.last_outcome = 'applied';
      break;
    }

    case 'buildJobEnded': {
      const p = ev.payload.value;
      const existing = p.job ? findBuildJob(next.jobs, p.job.id) : null;
      const rec = applyBuildJobPayload(existing, p, 'build.job.ended');
      next.jobs = upsertBuildJob(next.jobs, rec);
      const st = ensureQueueStatus(next);
      if (st.running_job_id === rec.id) {
        st.running_job_id = '';
      }
      st.length = countActiveQueuedJobs(next.jobs);
      next.last_outcome = 'applied';
      break;
    }

    default:
      next.last_outcome = 'unknown_event';
  }

  return next;
}

export function reduceBuildq(prev: BuildqState, frame: ServerFrame | null | undefined): BuildqState {
  if (!frame) {
    const next = cloneState(prev);
    next.last_outcome = 'ignored';
    return next;
  }
  switch (frame.frame.case) {
    case 'snapshot':
      return reduceBuildqSnapshot(prev, frame.frame.value);
    case 'event':
      return reduceBuildqEvent(prev, frame.frame.value);
    case 'batch':
      if (frame.frame.value.events.length === 0) {
        const next = cloneState(prev);
        next.last_outcome = 'ignored';
        return next;
      }
      return reduceBatch(prev, frame.frame.value, reduceBuildqEvent);
    case 'resync': {
      const next = cloneState(prev);
      applyResyncFrame(next, frame.frame.value, 'buildq');
      return next;
    }
    default: {
      const next = cloneState(prev);
      next.last_outcome = 'ignored';
      return next;
    }
  }
}
