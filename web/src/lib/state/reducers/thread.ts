// Pure reducer for topic `thread:<id>` (matches `backend/internal/stream/reducers/thread.go`).

import { TurnState, TurnStateSchema } from '$lib/gen/guildhall/v1/run_pb';
import {
  PresenceStateSchema,
  type AgentTool,
  type ApprovalPayload,
  type Event as StreamEvent,
  type PresenceUpdate,
  type ServerFrame,
  type Snapshot,
  type TypingUpdate
} from '$lib/gen/guildhall/v1/stream_pb';
import {
  MessageKind,
  MessageKindSchema,
  MessageMode,
  MessageModeSchema,
  MessageState,
  MessageStateSchema,
  SideEffectStateSchema,
  ThreadStatus,
  ThreadStatusSchema,
  ThreadVisibilitySchema,
  type SideEffect
} from '$lib/gen/guildhall/v1/thread_pb';
import { applyResyncFrame, checkTopicMatch, eventGate, reduceBatch, resetForSnapshot } from './protocol';
import {
  applyBuildJobPayload,
  applyBuildJobRouted,
  base64ToBytes,
  buildJobFromProto,
  bytesToBase64,
  cloneState,
  compareCodepoints,
  concatBytes,
  enumName,
  findBuildJob,
  messageFromProto,
  optNum,
  reactionsFromProto,
  signOffFromProto,
  threadFromProto,
  turnFromProto,
  upsertBuildJob,
  upsertSignOff,
  type AgentFileChangeState,
  type AgentQuestionState,
  type AgentToolState,
  type ApprovalState,
  type BaseState,
  type BuildJobRecord,
  type CatchUpCardState,
  type DecisionRecord,
  type InterruptedState,
  type LockState,
  type MemberPresenceState,
  type MessageRecord,
  type PlanStepState,
  type SideEffectRecord,
  type SignOffRequestRecord,
  type StreamingTextState,
  type ThreadRecord,
  type TurnRecord,
  type TurnWaitingDetailState,
  type TurnWaitingState
} from './types';

export interface ThreadState extends BaseState {
  thread: ThreadRecord | null;
  messages: MessageRecord[];
  running_turn: TurnRecord | null;
  last_turn: TurnRecord | null;
  queued: MessageRecord[];
  waiting: TurnWaitingState | null;
  streaming_items: StreamingTextState[];
  plan: PlanStepState[];
  tools: AgentToolState[];
  files_changed: AgentFileChangeState[];
  pending_question: AgentQuestionState | null;
  approvals: ApprovalState[];
  locks: LockState[];
  catch_up: CatchUpCardState | null;
  side_effects: SideEffectRecord[];
  jobs: BuildJobRecord[];
  signoffs: SignOffRequestRecord[];
  decisions: DecisionRecord[];
  interrupted: InterruptedState | null;
  presence: MemberPresenceState[];
  typing_member_ids: string[];
}

export function newThreadState(topic: string): ThreadState {
  return {
    topic,
    last_seq: 0,
    has_snapshot: false,
    needs_resync: false,
    resync_reason: '',
    resync_from_seq: 0,
    last_outcome: '',
    thread: null,
    messages: [],
    running_turn: null,
    last_turn: null,
    queued: [],
    waiting: null,
    streaming_items: [],
    plan: [],
    tools: [],
    files_changed: [],
    pending_question: null,
    approvals: [],
    locks: [],
    catch_up: null,
    side_effects: [],
    jobs: [],
    signoffs: [],
    decisions: [],
    interrupted: null,
    presence: [],
    typing_member_ids: []
  };
}

function threadIdFromState(s: ThreadState): string {
  if (s.thread && s.thread.id !== '') return s.thread.id;
  return s.topic.startsWith('thread:') ? s.topic.slice('thread:'.length) : s.topic;
}

function sideEffectFromProto(se: SideEffect): SideEffectRecord {
  return {
    id: se.id,
    origin_kind: se.originKind,
    origin_id: se.originId,
    thread_id: se.threadId,
    initiator_id: se.initiatorId,
    kind: se.kind,
    target: se.target,
    state: enumName(SideEffectStateSchema, se.state),
    attempts: se.attempts,
    result: se.result,
    created_at: Number(se.createdAt),
    updated_at: Number(se.updatedAt),
    resolved_by: se.resolvedBy,
    resolution: se.resolution
  };
}

function upsertMessage(list: MessageRecord[], msg: MessageRecord): MessageRecord[] {
  const idx = list.findIndex((m) => m.id === msg.id);
  if (idx >= 0) {
    list[idx] = msg;
    return list;
  }
  list.push(msg);
  return list;
}

function removeMessageById(list: MessageRecord[], id: string): MessageRecord[] {
  return list.filter((m) => m.id !== id);
}

function removeString(list: string[], val: string): string[] {
  if (val === '' || list.length === 0) return list;
  return list.filter((s) => s !== val);
}

function touchThreadMeta(s: ThreadState, ev: StreamEvent): void {
  if (!s.thread) return;
  s.thread.last_seq = Number(ev.seq);
  const at = Number(ev.at);
  if (at > 0) {
    s.thread.updated_at = at;
  }
}

function upsertTool(s: ThreadState, t: AgentTool): void {
  const callId = t.callId;
  const idx = s.tools.findIndex((item) => item.call_id === callId);
  if (idx >= 0) {
    const cur = s.tools[idx];
    if (t.turnId !== '') cur.turn_id = t.turnId;
    if (t.tool !== '') cur.tool = t.tool;
    if (t.title !== '') cur.title = t.title;
    if (t.inputSummary !== '') cur.input_summary = t.inputSummary;
    if (t.outputSummary !== '') cur.output_summary = t.outputSummary;
    if (t.state !== '') cur.state = t.state;
    if (t.exitCode !== undefined) cur.exit_code = t.exitCode;
    return;
  }
  s.tools.push({
    turn_id: t.turnId,
    call_id: callId,
    tool: t.tool,
    title: t.title,
    input_summary: t.inputSummary,
    output_summary: t.outputSummary,
    state: t.state,
    exit_code: optNum(t.exitCode),
    terminal_output_base64: ''
  });
}

function upsertApproval(s: ThreadState, a: ApprovalPayload): void {
  const rec: ApprovalState = {
    approval_id: a.approvalId,
    category: a.category,
    state: a.state,
    feishu_instance: a.feishuInstance,
    deadline: optNum(a.deadline),
    summary: a.summary
  };
  const idx = s.approvals.findIndex((item) => item.approval_id === rec.approval_id);
  if (idx >= 0) s.approvals[idx] = rec;
  else s.approvals.push(rec);
}

function upsertLock(s: ThreadState, l: LockState): void {
  const idx = s.locks.findIndex((item) => item.resource === l.resource);
  if (idx >= 0) s.locks[idx] = l;
  else s.locks.push(l);
}

function upsertSideEffect(s: ThreadState, se: SideEffectRecord): void {
  const idx = s.side_effects.findIndex((item) => item.id === se.id);
  if (idx >= 0) s.side_effects[idx] = se;
  else s.side_effects.push(se);
}

function reduceThreadSnapshot(prev: ThreadState, snap: Snapshot | undefined): ThreadState {
  if (!snap || !checkTopicMatch(prev.topic, snap.topic, 'thread')) {
    const next = cloneState(prev);
    next.last_outcome = 'ignored_topic';
    return next;
  }
  if (snap.state.case !== 'thread' || !snap.state.value) {
    const next = cloneState(prev);
    next.last_outcome = 'ignored';
    return next;
  }
  const data = snap.state.value;
  return {
    ...newThreadState(snap.topic),
    ...resetForSnapshot(snap.topic, Number(snap.seq)),
    thread: threadFromProto(data.thread),
    messages: data.messages.map((m) => messageFromProto(m)),
    running_turn: turnFromProto(data.runningTurn),
    queued: data.queued.map((m) => messageFromProto(m)),
    catch_up: data.catchUp
      ? {
          thread_id: data.catchUp.threadId,
          text: data.catchUp.text,
          updated_at: Number(data.catchUp.updatedAt),
          updated_by: data.catchUp.updatedBy,
          version: Number(data.catchUp.version),
          covers_up_to_seq: Number(data.catchUp.coversUpToSeq)
        }
      : null,
    side_effects: data.openSideEffects.map((se) => sideEffectFromProto(se)),
    jobs: data.jobs.map((j) => buildJobFromProto(j)),
    signoffs: data.signoffs.map((so) => signOffFromProto(so))
  };
}

function reduceThreadPresence(prev: ThreadState, p: PresenceUpdate | undefined): ThreadState {
  const next = cloneState(prev);
  const tid = threadIdFromState(next);
  if (!p || p.threadId === '' || (tid !== '' && p.threadId !== tid)) {
    next.last_outcome = 'ignored_topic';
    return next;
  }
  const pres: MemberPresenceState[] = p.members.map((m) => ({
    member_id: m.memberId,
    state: enumName(PresenceStateSchema, m.state)
  }));
  pres.sort((a, b) => compareCodepoints(a.member_id, b.member_id));
  next.presence = pres;
  next.last_outcome = 'ephemeral';
  return next;
}

function reduceThreadTyping(prev: ThreadState, t: TypingUpdate | undefined): ThreadState {
  const next = cloneState(prev);
  const tid = threadIdFromState(next);
  if (!t || t.threadId === '' || (tid !== '' && t.threadId !== tid)) {
    next.last_outcome = 'ignored_topic';
    return next;
  }
  if (t.memberId !== '' && !next.typing_member_ids.includes(t.memberId)) {
    next.typing_member_ids.push(t.memberId);
    next.typing_member_ids.sort(compareCodepoints);
  }
  next.last_outcome = 'ephemeral';
  return next;
}

function reduceThreadEvent(prev: ThreadState, ev: StreamEvent): ThreadState {
  const next = cloneState(prev);
  if (!eventGate(next, ev, 'thread')) {
    return next;
  }

  switch (ev.payload.case) {
    case 'messageAdded': {
      const mProto = ev.payload.value.message;
      if (mProto) {
        const msg = messageFromProto(mProto);
        next.messages = upsertMessage(next.messages, msg);
        next.typing_member_ids = removeString(next.typing_member_ids, msg.sender_id);
        if (msg.state === enumName(MessageStateSchema, MessageState.QUEUED)) {
          next.queued = upsertMessage(next.queued, cloneState(msg));
          if (next.thread) {
            next.thread.queued_messages = next.queued.length;
          }
        }
        if (msg.mode === enumName(MessageModeSchema, MessageMode.STEER) && next.running_turn) {
          next.running_turn.state = enumName(TurnStateSchema, TurnState.STEERING);
        }
        if (msg.kind === enumName(MessageKindSchema, MessageKind.PROMPT) && next.pending_question) {
          next.pending_question = null;
          if (
            next.thread &&
            next.thread.status === enumName(ThreadStatusSchema, ThreadStatus.NEEDS_INPUT) &&
            next.running_turn
          ) {
            next.thread.status = enumName(ThreadStatusSchema, ThreadStatus.RUNNING);
          }
        }
        touchThreadMeta(next, ev);
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'messageEdited': {
      const mProto = ev.payload.value.message;
      if (mProto) {
        const msg = messageFromProto(mProto);
        next.messages = upsertMessage(next.messages, msg);
        for (let i = 0; i < next.queued.length; i++) {
          if (next.queued[i].id === msg.id) {
            next.queued[i] = cloneState(msg);
          }
        }
        touchThreadMeta(next, ev);
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'messageWithdrawn': {
      const mProto = ev.payload.value.message;
      if (mProto) {
        const msg = messageFromProto(mProto);
        if (msg.state === enumName(MessageStateSchema, MessageState.UNSPECIFIED)) {
          msg.state = enumName(MessageStateSchema, MessageState.WITHDRAWN);
        }
        next.messages = upsertMessage(next.messages, msg);
        next.queued = removeMessageById(next.queued, msg.id);
        if (next.thread) {
          next.thread.queued_messages = next.queued.length;
        }
        touchThreadMeta(next, ev);
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'queueChanged': {
      const p = ev.payload.value;
      const byId = new Map<string, MessageRecord>();
      for (const m of next.messages) byId.set(m.id, m);
      for (const m of next.queued) byId.set(m.id, m);
      next.queued = p.messageIds.map((id) => {
        const existing = byId.get(id);
        if (existing) return cloneState(existing);
        return {
          id,
          thread_id: p.threadId,
          seq: 0,
          sender_id: '',
          client_msg_id: '',
          kind: '',
          mode: '',
          state: enumName(MessageStateSchema, MessageState.QUEUED),
          text: '',
          attachments: [],
          turn_id: '',
          created_at: 0,
          reactions: [],
          reply_to_id: ''
        };
      });
      if (next.thread) {
        next.thread.queued_messages = next.queued.length;
      }
      touchThreadMeta(next, ev);
      next.last_outcome = 'applied';
      break;
    }

    case 'turnStarted': {
      const turn = turnFromProto(ev.payload.value.turn);
      if (turn) {
        next.running_turn = turn;
        next.waiting = null;
        next.pending_question = null;
        next.interrupted = null;
        next.streaming_items = [];
        next.plan = [];
        next.tools = [];
        next.files_changed = [];
        if (next.thread) {
          next.thread.status = enumName(ThreadStatusSchema, ThreadStatus.RUNNING);
          next.thread.waiting_reason = '';
        }
        if (turn.merged_message_seqs.length > 0) {
          const merged = new Set(turn.merged_message_seqs);
          const inTurn = enumName(MessageStateSchema, MessageState.IN_TURN);
          for (const m of next.messages) {
            if (merged.has(m.seq)) {
              m.state = inTurn;
              m.turn_id = turn.id;
            }
          }
          next.queued = next.queued.filter((q) => !merged.has(q.seq));
          if (next.thread) {
            next.thread.queued_messages = next.queued.length;
          }
        }
        touchThreadMeta(next, ev);
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'turnWaiting': {
      const p = ev.payload.value;
      let detail: TurnWaitingDetailState | null = null;
      if (p.detail) {
        detail = {
          window_end_at: optNum(p.detail.windowEndAt),
          window_start_at: optNum(p.detail.windowStartAt),
          eta_at: optNum(p.detail.etaAt),
          expected_duration_s: optNum(p.detail.expectedDurationS),
          n_ahead: optNum(p.detail.nAhead),
          started_by_name: p.detail.startedByName,
          action_key: p.detail.actionKey,
          lock_resource: p.detail.lockResource,
          job_id: p.detail.jobId
        };
      }
      next.waiting = {
        turn_id: p.turnId,
        reason: p.reason,
        detail
      };
      if (next.running_turn && (p.turnId === '' || next.running_turn.id === p.turnId)) {
        next.running_turn.state = enumName(TurnStateSchema, TurnState.WAITING);
      }
      if (next.thread) {
        next.thread.status = enumName(ThreadStatusSchema, ThreadStatus.WAITING);
        next.thread.waiting_reason = p.reason;
      }
      touchThreadMeta(next, ev);
      next.last_outcome = 'applied';
      break;
    }

    case 'turnEnded': {
      const turnProto = ev.payload.value.turn;
      if (turnProto) {
        const turn = turnFromProto(turnProto)!;
        next.last_turn = turn;
        next.running_turn = null;
        next.waiting = null;
        next.pending_question = null;
        next.streaming_items = [];
        if (next.thread) {
          next.thread.waiting_reason = '';
          if (turnProto.state === TurnState.STOPPED) {
            next.thread.status = enumName(ThreadStatusSchema, ThreadStatus.STOPPED);
          } else if (turnProto.state === TurnState.INTERRUPTED) {
            next.thread.status = enumName(ThreadStatusSchema, ThreadStatus.INTERRUPTED);
          } else {
            next.thread.status = enumName(ThreadStatusSchema, ThreadStatus.IDLE);
          }
        }
        if (turnProto.state === TurnState.COMPLETED) {
          const inTurn = enumName(MessageStateSchema, MessageState.IN_TURN);
          const answered = enumName(MessageStateSchema, MessageState.ANSWERED);
          for (const m of next.messages) {
            if (m.turn_id === turn.id && m.state === inTurn) {
              m.state = answered;
            }
          }
        }
        touchThreadMeta(next, ev);
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'agentTextDelta': {
      const p = ev.payload.value;
      const idx = next.streaming_items.findIndex(
        (it) => it.item_id === p.itemId && it.kind === 'text'
      );
      if (idx >= 0) {
        next.streaming_items[idx].text += p.text;
      } else {
        next.streaming_items.push({
          turn_id: p.turnId,
          item_id: p.itemId,
          kind: 'text',
          text: p.text
        });
      }
      if (
        next.running_turn &&
        (next.running_turn.state === enumName(TurnStateSchema, TurnState.STEERING) ||
          next.running_turn.state === enumName(TurnStateSchema, TurnState.WAITING))
      ) {
        next.running_turn.state = enumName(TurnStateSchema, TurnState.RUNNING);
      }
      if (next.waiting) {
        next.waiting = null;
        if (next.thread) {
          next.thread.status = enumName(ThreadStatusSchema, ThreadStatus.RUNNING);
          next.thread.waiting_reason = '';
        }
      }
      touchThreadMeta(next, ev);
      next.last_outcome = 'applied';
      break;
    }

    case 'agentTextFinal': {
      const p = ev.payload.value;
      next.streaming_items = next.streaming_items.filter(
        (it) => !(it.item_id === p.itemId && it.kind === 'text')
      );
      if (p.messageId !== '') {
        next.messages = upsertMessage(next.messages, {
          id: p.messageId,
          thread_id: threadIdFromState(next),
          seq: Number(ev.seq),
          sender_id: '',
          client_msg_id: '',
          kind: enumName(MessageKindSchema, MessageKind.AGENT),
          mode: enumName(MessageModeSchema, MessageMode.UNSPECIFIED),
          state: enumName(MessageStateSchema, MessageState.ANSWERED),
          text: p.text,
          attachments: [],
          turn_id: p.turnId,
          created_at: Number(ev.at),
          reactions: [],
          reply_to_id: ''
        });
      }
      touchThreadMeta(next, ev);
      next.last_outcome = 'applied';
      break;
    }

    case 'agentReasoningSummary': {
      const p = ev.payload.value;
      const idx = next.streaming_items.findIndex(
        (it) => it.item_id === p.itemId && it.kind === 'reasoning'
      );
      if (idx >= 0) {
        next.streaming_items[idx].text = p.text;
      } else {
        next.streaming_items.push({
          turn_id: p.turnId,
          item_id: p.itemId,
          kind: 'reasoning',
          text: p.text
        });
      }
      touchThreadMeta(next, ev);
      next.last_outcome = 'applied';
      break;
    }

    case 'agentPlan': {
      next.plan = ev.payload.value.steps.map((st) => ({
        title: st.title,
        state: st.state
      }));
      touchThreadMeta(next, ev);
      next.last_outcome = 'applied';
      break;
    }

    case 'agentToolStarted':
    case 'agentToolUpdated':
    case 'agentToolEnded':
      upsertTool(next, ev.payload.value);
      touchThreadMeta(next, ev);
      next.last_outcome = 'applied';
      break;

    case 'agentTerminalOutput': {
      const p = ev.payload.value;
      let idx = next.tools.findIndex((t) => t.call_id === p.callId);
      if (idx < 0) {
        next.tools.push({
          turn_id: p.turnId,
          call_id: p.callId,
          tool: '',
          title: '',
          input_summary: '',
          output_summary: '',
          state: 'running',
          exit_code: null,
          terminal_output_base64: ''
        });
        idx = next.tools.length - 1;
      }
      const existing = base64ToBytes(next.tools[idx].terminal_output_base64);
      const combined = concatBytes(existing, p.data);
      next.tools[idx].terminal_output_base64 = bytesToBase64(combined);
      touchThreadMeta(next, ev);
      next.last_outcome = 'applied';
      break;
    }

    case 'agentFileChanged': {
      const p = ev.payload.value;
      const fc: AgentFileChangeState = {
        turn_id: p.turnId,
        path: p.path,
        change: p.change,
        additions: p.additions,
        deletions: p.deletions
      };
      const idx = next.files_changed.findIndex((f) => f.path === fc.path);
      if (idx >= 0) next.files_changed[idx] = fc;
      else next.files_changed.push(fc);
      touchThreadMeta(next, ev);
      next.last_outcome = 'applied';
      break;
    }

    case 'agentUsage': {
      const p = ev.payload.value;
      if (next.running_turn) {
        if (p.turnId === '' || next.running_turn.id === p.turnId) {
          next.running_turn.tokens_in = Number(p.tokensIn);
          next.running_turn.tokens_out = Number(p.tokensOut);
          next.running_turn.cost_micro = Number(p.costMicro);
        }
        touchThreadMeta(next, ev);
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'agentQuestion': {
      const p = ev.payload.value;
      next.pending_question = {
        turn_id: p.turnId,
        question: p.question,
        options: [...p.options]
      };
      if (next.thread) {
        next.thread.status = enumName(ThreadStatusSchema, ThreadStatus.NEEDS_INPUT);
      }
      touchThreadMeta(next, ev);
      next.last_outcome = 'applied';
      break;
    }

    case 'approvalRequested':
    case 'approvalUpdated':
      upsertApproval(next, ev.payload.value);
      touchThreadMeta(next, ev);
      next.last_outcome = 'applied';
      break;

    case 'buildJobQueued': {
      const p = ev.payload.value;
      const existing = p.job ? findBuildJob(next.jobs, p.job.id) : null;
      next.jobs = upsertBuildJob(next.jobs, applyBuildJobPayload(existing, p, 'build.job.queued'));
      touchThreadMeta(next, ev);
      next.last_outcome = 'applied';
      break;
    }

    case 'buildJobPosition': {
      const p = ev.payload.value;
      const existing = p.job ? findBuildJob(next.jobs, p.job.id) : null;
      next.jobs = upsertBuildJob(next.jobs, applyBuildJobPayload(existing, p, 'build.job.position'));
      touchThreadMeta(next, ev);
      next.last_outcome = 'applied';
      break;
    }

    case 'buildJobStarted': {
      const p = ev.payload.value;
      const existing = p.job ? findBuildJob(next.jobs, p.job.id) : null;
      next.jobs = upsertBuildJob(next.jobs, applyBuildJobPayload(existing, p, 'build.job.started'));
      touchThreadMeta(next, ev);
      next.last_outcome = 'applied';
      break;
    }

    case 'buildJobProgress': {
      const p = ev.payload.value;
      const existing = p.job ? findBuildJob(next.jobs, p.job.id) : null;
      next.jobs = upsertBuildJob(next.jobs, applyBuildJobPayload(existing, p, 'build.job.progress'));
      touchThreadMeta(next, ev);
      next.last_outcome = 'applied';
      break;
    }

    case 'buildJobEnded': {
      const p = ev.payload.value;
      const existing = p.job ? findBuildJob(next.jobs, p.job.id) : null;
      next.jobs = upsertBuildJob(next.jobs, applyBuildJobPayload(existing, p, 'build.job.ended'));
      touchThreadMeta(next, ev);
      next.last_outcome = 'applied';
      break;
    }

    case 'buildJobRouted': {
      const p = ev.payload.value;
      const j = findBuildJob(next.jobs, p.jobId);
      if (j) applyBuildJobRouted(j, p);
      touchThreadMeta(next, ev);
      next.last_outcome = 'applied';
      break;
    }

    case 'lockWaiting': {
      const p = ev.payload.value;
      upsertLock(next, {
        resource: p.resource,
        state: 'waiting',
        holder_turn_id: p.holderTurnId,
        fencing_token: Number(p.fencingToken),
        waiting_turn_id: p.waitingTurnId
      });
      touchThreadMeta(next, ev);
      next.last_outcome = 'applied';
      break;
    }

    case 'lockAcquired': {
      const p = ev.payload.value;
      upsertLock(next, {
        resource: p.resource,
        state: 'held',
        holder_turn_id: p.holderTurnId,
        fencing_token: Number(p.fencingToken),
        waiting_turn_id: ''
      });
      touchThreadMeta(next, ev);
      next.last_outcome = 'applied';
      break;
    }

    case 'lockReleased': {
      const resource = ev.payload.value.resource;
      next.locks = next.locks.filter((l) => l.resource !== resource);
      touchThreadMeta(next, ev);
      next.last_outcome = 'applied';
      break;
    }

    case 'sideEffectPlanned':
    case 'sideEffectConfirmed':
    case 'sideEffectFailed':
    case 'sideEffectUncertain':
      if (ev.payload.value.sideEffect) {
        upsertSideEffect(next, sideEffectFromProto(ev.payload.value.sideEffect));
        touchThreadMeta(next, ev);
      }
      next.last_outcome = 'applied';
      break;

    case 'catchupUpdated': {
      const c = ev.payload.value.card;
      if (c) {
        next.catch_up = {
          thread_id: c.threadId,
          text: c.text,
          updated_at: Number(c.updatedAt),
          updated_by: c.updatedBy,
          version: Number(c.version),
          covers_up_to_seq: Number(c.coversUpToSeq)
        };
        touchThreadMeta(next, ev);
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'commentAdded': {
      const mProto = ev.payload.value.message;
      if (mProto) {
        const msg = messageFromProto(mProto);
        next.messages = upsertMessage(next.messages, msg);
        next.typing_member_ids = removeString(next.typing_member_ids, msg.sender_id);
        touchThreadMeta(next, ev);
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'reactionChanged': {
      const p = ev.payload.value;
      for (const m of next.messages) {
        if (m.id === p.messageId) {
          m.reactions = reactionsFromProto(p.reactions);
          break;
        }
      }
      touchThreadMeta(next, ev);
      next.last_outcome = 'applied';
      break;
    }

    case 'decisionPinned': {
      const d = ev.payload.value.decision;
      if (d) {
        const rec: DecisionRecord = {
          id: d.id,
          thread_id: d.threadId,
          message_id: d.messageId,
          what: d.what,
          why: d.why,
          who: d.who,
          at: Number(d.at)
        };
        const idx = next.decisions.findIndex((item) => item.id === rec.id);
        if (idx >= 0) next.decisions[idx] = rec;
        else next.decisions.push(rec);
        touchThreadMeta(next, ev);
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'threadRenamed': {
      const t = ev.payload.value.thread;
      if (t) {
        if (!next.thread) {
          next.thread = threadFromProto(t);
        } else {
          next.thread.title = t.title;
        }
        touchThreadMeta(next, ev);
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'threadStatus': {
      const t = ev.payload.value.thread;
      if (t) {
        if (!next.thread) {
          next.thread = threadFromProto(t);
        } else {
          next.thread.status = enumName(ThreadStatusSchema, t.status);
          next.thread.waiting_reason = t.waitingReason;
        }
        if (t.status !== ThreadStatus.WAITING) {
          next.waiting = null;
        }
        if (t.status !== ThreadStatus.INTERRUPTED) {
          next.interrupted = null;
        }
        touchThreadMeta(next, ev);
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'threadInterrupted': {
      const p = ev.payload.value;
      next.interrupted = {
        confirmed: [...p.confirmed],
        uncertain: [...p.uncertain]
      };
      if (next.thread) {
        next.thread.status = enumName(ThreadStatusSchema, ThreadStatus.INTERRUPTED);
        next.thread.waiting_reason = '';
      }
      if (next.running_turn) {
        const ended = cloneState(next.running_turn);
        ended.state = enumName(TurnStateSchema, TurnState.INTERRUPTED);
        next.last_turn = ended;
        next.running_turn = null;
      }
      next.waiting = null;
      next.pending_question = null;
      touchThreadMeta(next, ev);
      next.last_outcome = 'applied';
      break;
    }

    case 'threadMovedToProject': {
      const t = ev.payload.value.thread;
      if (t) {
        if (!next.thread) {
          next.thread = threadFromProto(t);
        } else {
          next.thread.project_id = t.projectId;
          next.thread.visibility = enumName(ThreadVisibilitySchema, t.visibility);
          if (t.title !== '') {
            next.thread.title = t.title;
          }
        }
        touchThreadMeta(next, ev);
      }
      next.last_outcome = 'applied';
      break;
    }

    case 'releaseSignoffRequested':
    case 'releaseSignoffUpdated':
      if (ev.payload.value.request) {
        upsertSignOff(next.signoffs, signOffFromProto(ev.payload.value.request));
        touchThreadMeta(next, ev);
      }
      next.last_outcome = 'applied';
      break;

    default:
      next.last_outcome = 'unknown_event';
  }

  return next;
}

export function reduceThread(
  prev: ThreadState,
  frame: ServerFrame | null | undefined
): ThreadState {
  if (!frame) {
    const next = cloneState(prev);
    next.last_outcome = 'ignored';
    return next;
  }
  switch (frame.frame.case) {
    case 'snapshot':
      return reduceThreadSnapshot(prev, frame.frame.value);
    case 'event':
      return reduceThreadEvent(prev, frame.frame.value);
    case 'batch':
      if (frame.frame.value.events.length === 0) {
        const next = cloneState(prev);
        next.last_outcome = 'ignored';
        return next;
      }
      return reduceBatch(prev, frame.frame.value, reduceThreadEvent);
    case 'resync': {
      const next = cloneState(prev);
      applyResyncFrame(next, frame.frame.value, 'thread');
      return next;
    }
    case 'presenceUpdate':
      return reduceThreadPresence(prev, frame.frame.value);
    case 'typingUpdate':
      return reduceThreadTyping(prev, frame.frame.value);
    default: {
      const next = cloneState(prev);
      next.last_outcome = 'ignored';
      return next;
    }
  }
}
