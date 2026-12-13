// Pure reducer for topic `project:<id>` (matches `backend/internal/stream/reducers/project.go`).

import { SyncStateSchema, type BacklogItem, type BoardCard } from '$lib/gen/guildhall/v1/backlog_pb';
import type { DailyLogEntry } from '$lib/gen/guildhall/v1/dailylog_pb';
import type { Project } from '$lib/gen/guildhall/v1/project_pb';
import type { Event as StreamEvent, ServerFrame, Snapshot } from '$lib/gen/guildhall/v1/stream_pb';
import { applyResyncFrame, checkTopicMatch, eventGate, reduceBatch, resetForSnapshot } from './protocol';
import {
  cloneState,
  enumName,
  threadFromProto,
  upsertThreadRecord,
  type BacklogItemRecord,
  type BaseState,
  type BoardCardState,
  type DailyLogEntryRecord,
  type ProjectRecord,
  type ThreadRecord
} from './types';

export interface ProjectState extends BaseState {
  project: ProjectRecord | null;
  threads: ThreadRecord[];
  backlog: BacklogItemRecord[];
  daily_log: DailyLogEntryRecord[];
  metadata_only: boolean;
}

export function newProjectState(topic: string): ProjectState {
  return {
    topic,
    last_seq: 0,
    has_snapshot: false,
    needs_resync: false,
    resync_reason: '',
    resync_from_seq: 0,
    last_outcome: '',
    project: null,
    threads: [],
    backlog: [],
    daily_log: [],
    metadata_only: false
  };
}

function projectFromProto(p: Project | undefined): ProjectRecord | null {
  if (!p) return null;
  return {
    id: p.id,
    organization_id: p.organizationId,
    name: p.name,
    stage: p.stage,
    default_backend: p.defaultBackend,
    feishu_group_id: p.feishuGroupId,
    feishu_base_app: p.feishuBaseApp,
    repository_ids: [...p.repositoryIds],
    created_at: Number(p.createdAt),
    version: Number(p.version),
    department_id: p.departmentId
  };
}

function boardCardFromProto(c: BoardCard | undefined): BoardCardState | null {
  if (!c) return null;
  return {
    backlog_item_id: c.backlogItemId,
    column: c.column,
    sort_key: c.sortKey,
    version: Number(c.version)
  };
}

function backlogItemFromProto(b: BacklogItem): BacklogItemRecord {
  return {
    id: b.id,
    project_id: b.projectId,
    key: b.key,
    title: b.title,
    fields_json: b.fieldsJson,
    version: Number(b.version),
    feishu_record_id: b.feishuRecordId,
    sync_state: enumName(SyncStateSchema, b.syncState),
    conflicts: b.conflicts.map((c) => ({
      field: c.field,
      local_json: c.localJson,
      remote_json: c.remoteJson,
      base_json: c.baseJson
    })),
    updated_by: b.updatedBy,
    updated_at: Number(b.updatedAt),
    card: boardCardFromProto(b.card)
  };
}

function dailyLogEntryFromProto(e: DailyLogEntry): DailyLogEntryRecord {
  return {
    id: e.id,
    project_id: e.projectId,
    day: e.day,
    kind: e.kind,
    ref: e.ref,
    body: e.body,
    at: Number(e.at)
  };
}

function reduceProjectSnapshot(prev: ProjectState, snap: Snapshot | undefined): ProjectState {
  if (!snap || !checkTopicMatch(prev.topic, snap.topic, 'project')) {
    const next = cloneState(prev);
    next.last_outcome = 'ignored_topic';
    return next;
  }
  if (snap.state.case !== 'project' || !snap.state.value) {
    const next = cloneState(prev);
    next.last_outcome = 'ignored';
    return next;
  }
  const data = snap.state.value;
  const threads: ThreadRecord[] = [];
  for (const t of data.threads) {
    const tr = threadFromProto(t);
    if (tr) threads.push(tr);
  }
  return {
    ...resetForSnapshot(snap.topic, Number(snap.seq)),
    project: projectFromProto(data.project),
    threads,
    backlog: data.backlog.map((b) => backlogItemFromProto(b)),
    daily_log: data.dailyLog.map((d) => dailyLogEntryFromProto(d)),
    metadata_only: data.metadataOnly
  };
}

function reduceProjectEvent(prev: ProjectState, ev: StreamEvent): ProjectState {
  const next = cloneState(prev);
  if (!eventGate(next, ev, 'project')) {
    return next;
  }

  switch (ev.payload.case) {
    case 'threadUpdated':
    case 'threadRenamed':
    case 'threadStatus': {
      const tr = threadFromProto(ev.payload.value.thread);
      if (tr) {
        next.threads = upsertThreadRecord(next.threads, tr);
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'threadMovedToProject': {
      const tr = threadFromProto(ev.payload.value.thread);
      if (tr) {
        if (next.project && tr.project_id !== next.project.id) {
          next.threads = next.threads.filter((existing) => existing.id !== tr.id);
        } else {
          next.threads = upsertThreadRecord(next.threads, tr);
        }
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'backlogUpdated': {
      const item = ev.payload.value.item;
      if (item) {
        const rec = backlogItemFromProto(item);
        const idx = next.backlog.findIndex((b) => b.id === rec.id);
        if (idx >= 0) next.backlog[idx] = rec;
        else next.backlog.push(rec);
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'boardCardMoved': {
      const card = boardCardFromProto(ev.payload.value.card);
      if (card) {
        const idx = next.backlog.findIndex((b) => b.id === card.backlog_item_id);
        if (idx >= 0) {
          next.backlog[idx].card = card;
        }
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'dailylogAdded': {
      const entry = ev.payload.value.entry;
      if (entry) {
        const rec = dailyLogEntryFromProto(entry);
        const idx = next.daily_log.findIndex((d) => d.id === rec.id);
        if (idx >= 0) next.daily_log[idx] = rec;
        else next.daily_log.push(rec);
      }
      next.last_outcome = 'applied';
      break;
    }

    default:
      next.last_outcome = 'unknown_event';
  }

  return next;
}

export function reduceProject(
  prev: ProjectState,
  frame: ServerFrame | null | undefined
): ProjectState {
  if (!frame) {
    const next = cloneState(prev);
    next.last_outcome = 'ignored';
    return next;
  }
  switch (frame.frame.case) {
    case 'snapshot':
      return reduceProjectSnapshot(prev, frame.frame.value);
    case 'event':
      return reduceProjectEvent(prev, frame.frame.value);
    case 'batch':
      if (frame.frame.value.events.length === 0) {
        const next = cloneState(prev);
        next.last_outcome = 'ignored';
        return next;
      }
      return reduceBatch(prev, frame.frame.value, reduceProjectEvent);
    case 'resync': {
      const next = cloneState(prev);
      applyResyncFrame(next, frame.frame.value, 'project');
      return next;
    }
    default: {
      const next = cloneState(prev);
      next.last_outcome = 'ignored';
      return next;
    }
  }
}
