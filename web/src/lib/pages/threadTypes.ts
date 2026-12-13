// Shared TypeScript interfaces for P05 ThreadPage (kept in `.ts` so plain `tsc --noEmit`
// resolves named type imports without needing `.svelte` module exports).

import type { BuildJob } from '$lib/gen/guildhall/v1/build_pb';
import type {
  CatchUpCard,
  Decision,
  Message,
  MessageMode,
  SideEffect,
  SideEffectAction,
  SignOffDecision,
  SignOffRequest,
  Thread
} from '$lib/gen/guildhall/v1/thread_pb';

export interface ThreadToolEvent {
  readonly callId: string;
  readonly tool: string;
  readonly title: string;
  readonly state: string;
  readonly outputSummary?: string;
  readonly exitCode?: number;
}

export interface ThreadPrCommitEvent {
  readonly id: string;
  readonly title: string;
  readonly sha?: string;
  readonly prNumber?: number;
  readonly url?: string;
  readonly status?: string;
}

export interface ThreadWaitNotice {
  readonly reason: 'memory' | 'heavy_window' | 'heavy_window_manual' | 'agent_slot' | 'shared_slot';
  readonly start?: string;
  readonly end?: string;
  readonly countdownMs?: number;
  readonly startedByName?: string;
  readonly minutes?: number;
  readonly nAhead?: number;
  readonly backend?: string;
}

export interface ThreadFileChange {
  readonly path: string;
  readonly change: string;
  readonly additions: number;
  readonly deletions: number;
}

export interface ThreadLockInfo {
  readonly resource: string;
  readonly state: 'held' | 'waiting';
  readonly holder: string;
  readonly fencingToken?: number;
}

export interface ThreadApprovalItem {
  readonly id: string;
  readonly category: string;
  readonly state: string;
  readonly summary: string;
  readonly feishuUrl: string;
}

export interface ThreadTimelineEvent {
  readonly id: string;
  readonly seq: number;
  readonly kind: 'message' | 'tool' | 'wait' | 'pr_commit' | 'build_job' | 'streaming';
  readonly message?: Message;
  readonly tool?: ThreadToolEvent;
  readonly wait?: ThreadWaitNotice;
  readonly prCommit?: ThreadPrCommitEvent;
  readonly job?: BuildJob;
  readonly streamText?: string;
  readonly backend?: string;
  readonly at?: number;
}

export interface ThreadPageData {
  readonly thread: Thread;
  readonly events: readonly ThreadTimelineEvent[];
  readonly queued?: readonly Message[];
  readonly catchUp?: CatchUpCard | null;
  readonly sideEffects?: readonly SideEffect[];
  readonly decisions?: readonly Decision[];
  readonly jobs?: readonly BuildJob[];
  readonly signoffs?: readonly SignOffRequest[];
  readonly approvals?: readonly ThreadApprovalItem[];
  readonly locks?: readonly ThreadLockInfo[];
  readonly filesChanged?: readonly ThreadFileChange[];
  readonly activeBackend?: string;
  readonly runningTurnId?: string;
  readonly streamingDelta?: string;
  readonly planSteps?: ReadonlyArray<{ readonly title: string; readonly state: string }>;
}

export interface ThreadPageApi {
  loadThread?: (threadId: string) => Promise<ThreadPageData>;
  sendMessage?: (input: {
    threadId: string;
    clientMsgId: string;
    text: string;
    mode: MessageMode;
    replyToId?: string;
  }) => Promise<Message | void>;
  addComment?: (input: {
    threadId: string;
    clientMsgId: string;
    text: string;
    replyToId?: string;
  }) => Promise<Message | void>;
  editQueuedMessage?: (messageId: string, text: string) => Promise<Message | void>;
  withdrawQueuedMessage?: (messageId: string) => Promise<void>;
  stopTurn?: (threadId: string, turnId: string) => Promise<void>;
  continueThread?: (threadId: string) => Promise<void>;
  restartThread?: (threadId: string) => Promise<void>;
  resolveSideEffect?: (id: string, action: SideEffectAction) => Promise<SideEffect | void>;
  editCatchUp?: (threadId: string, text: string, expectedVersion: number) => Promise<CatchUpCard | void>;
  react?: (messageId: string, emoji: string) => Promise<void>;
  pinDecision?: (threadId: string, messageId: string, what: string, why: string) => Promise<Decision | void>;
  tagMembers?: (threadId: string, memberIds: string[], all: boolean) => Promise<void>;
  branchThread?: (fromThread: string, fromSeq: number, title: string) => Promise<string | void>;
  signOffRelease?: (requestId: string, decision: SignOffDecision) => Promise<void>;
}
