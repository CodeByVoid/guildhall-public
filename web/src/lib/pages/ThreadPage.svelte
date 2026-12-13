<script lang="ts">
  // P05 Thread (Dev Plan §11.1, §11.5–§11.7, §14.1, R6, R13, R14, R48, R50).
  // - Virtualized WindowedList timeline: keeps DOM node count <= 1,500 even at 10,000 events!
  // - `?seq=<n>` scroll-to-event deep linking (P21 hook)
  // - Streaming deltas, "Coder" chip, tool calls, system wait notices (dynamic {start}/{end}/{countdown}),
  //   PR/commit cards, build jobs & release sign-offs (NEVER Approve on red-line approvals)
  // - Composer with Queue / Steer / Comment toggle, queued messages Edit & Withdraw, Stop, offline outbox
  // - Collapsible Catch-up card, Interrupted banner (Confirmed vs Uncertain side effects with
  //   Check / Run again / Discard + Continue / Restart)
  // - Tabbed mobile drawer: Live run / Branch & lock / Files / Build queue / Work Order / Feishu sync

  import { create } from '@bufbuild/protobuf';
  import { onMount, tick } from 'svelte';
  import {
    BuildService,
    ListQueueRequestSchema,
    type BuildJob
  } from '$lib/gen/guildhall/v1/build_pb';
  import {
    AddCommentRequestSchema,
    BranchThreadRequestSchema,
    ContinueRequestSchema,
    EditCatchUpCardRequestSchema,
    EditQueuedMessageRequestSchema,
    GetHistoryRequestSchema,
    GetThreadRequestSchema,
    MessageKind,
    MessageMode,
    MessageState,
    PinDecisionRequestSchema,
    ReactRequestSchema,
    ResolveSideEffectRequestSchema,
    RestartRequestSchema,
    SendMessageRequestSchema,
    SideEffectAction,
    SideEffectState,
    SignOffDecision,
    SignOffReleaseRequestSchema,
    SignOffState,
    StopTurnRequestSchema,
    TagRequestSchema,
    ThreadService,
    ThreadStatus,
    ThreadVisibility,
    WithdrawQueuedMessageRequestSchema,
    type CatchUpCard,
    type Decision,
    type Message,
    type SideEffect,
    type SignOffRequest,
    type Thread
  } from '$lib/gen/guildhall/v1/thread_pb';
  import { formatClockTime, localeStore, tStore, type Locale } from '$lib/l10n';
  import {
    createIdempotencyKey,
    outboxStore,
    parseGuildError,
    type OutboxEntry,
    type OutboxMessageMode,
    type OutboxStore
  } from '$lib/net';
  import { authStore, hubStatusStore, type AuthStore, type HubStatusStore } from '$lib/state';
  import Icon from '$lib/components/Icon.svelte';
  import WindowedList from '$lib/components/WindowedList.svelte';
  import { copyOf } from './copy';
  import {
    formatBudgetCap,
    formatRemainingCountdown,
    formatRouteLabel,
    isCoderBackend
  } from './format';
  import type {
    ThreadApprovalItem,
    ThreadFileChange,
    ThreadLockInfo,
    ThreadPageApi,
    ThreadPageData,
    ThreadTimelineEvent,
    ThreadWaitNotice
  } from './threadTypes';
  import './styles.css';

  interface Props {
    threadId: string;
    initialSeq?: number | null;
    auth?: AuthStore;
    hubStatus?: HubStatusStore;
    outbox?: OutboxStore;
    initialData?: ThreadPageData;
    api?: ThreadPageApi;
    viewportHeight?: number;
    baseHref?: string;
  }

  let {
    threadId,
    initialSeq = null,
    auth = authStore,
    hubStatus = hubStatusStore,
    outbox = outboxStore,
    initialData,
    api,
    viewportHeight = 460,
    baseHref = ''
  }: Props = $props();

  let authState = $derived($auth);
  let hubSnap = $derived($hubStatus);
  let outboxEntries = $derived($outbox);
  let locale = $derived($localeStore);
  let t = $derived($tStore);

  let thread = $state<Thread | null>(null);
  let events = $state<readonly ThreadTimelineEvent[]>([]);
  let queued = $state<readonly Message[]>([]);
  let catchUp = $state<CatchUpCard | null>(null);
  let sideEffects = $state<readonly SideEffect[]>([]);
  let decisions = $state<readonly Decision[]>([]);
  let jobs = $state<readonly BuildJob[]>([]);
  let signoffs = $state<readonly SignOffRequest[]>([]);
  let approvals = $state<readonly ThreadApprovalItem[]>([]);
  let locks = $state<readonly ThreadLockInfo[]>([]);
  let filesChanged = $state<readonly ThreadFileChange[]>([]);
  let activeBackend = $state('');
  let runningTurnId = $state('');
  let streamingDelta = $state('');
  let planSteps = $state<ReadonlyArray<{ readonly title: string; readonly state: string }>>([]);

  let loading = $state(false);
  let errorText = $state('');
  let statusMessage = $state('');

  // Composer state
  let composerText = $state('');
  let composerMode = $state<OutboxMessageMode>('queue');
  let sending = $state(false);
  let editingQueuedId = $state('');
  let editingQueuedText = $state('');

  // Catch-up card & drawer state
  let catchUpOpen = $state(false);
  let editingCatchUp = $state(false);
  let catchUpDraft = $state('');
  type DrawerTab = 'live' | 'branch' | 'files' | 'queue' | 'workorder' | 'feishu';
  let drawerOpen = $state(false);
  let drawerTab = $state<DrawerTab>('live');

  // Deep-link highlight & active action target
  let highlightedSeq = $state<number | null>(null);
  let activeMessageId = $state('');

  let listRef = $state<WindowedList<ThreadTimelineEvent> | undefined>(undefined);

  $effect(() => {
    if (!initialData) return;
    applyData(initialData);
  });

  function applyData(data: ThreadPageData): void {
    thread = data.thread;
    events = data.events;
    queued = data.queued ?? [];
    catchUp = data.catchUp ?? null;
    sideEffects = data.sideEffects ?? [];
    decisions = data.decisions ?? [];
    jobs = data.jobs ?? [];
    signoffs = data.signoffs ?? [];
    approvals = data.approvals ?? [];
    locks = data.locks ?? [];
    filesChanged = data.filesChanged ?? [];
    activeBackend = data.activeBackend ?? data.thread.backendOverride ?? '';
    runningTurnId = data.runningTurnId ?? '';
    streamingDelta = data.streamingDelta ?? '';
    planSteps = data.planSteps ?? [];
  }

  /** Build the flat virtualized timeline list (includes live streaming delta as final row if present). */
  let timelineItems = $derived.by((): readonly ThreadTimelineEvent[] => {
    if (!streamingDelta) return events;
    const lastSeq = events.length > 0 ? events[events.length - 1].seq : 0;
    return [
      ...events,
      {
        id: '__streaming__',
        seq: lastSeq + 1,
        kind: 'streaming',
        streamText: streamingDelta,
        backend: activeBackend
      }
    ];
  });

  let threadOutbox = $derived(outboxEntries.filter((e) => e.threadId === threadId));

  let confirmedEffects = $derived(
    sideEffects.filter((se) => se.state === SideEffectState.CONFIRMED)
  );
  let uncertainEffects = $derived(
    sideEffects.filter(
      (se) =>
        se.state === SideEffectState.UNCERTAIN ||
        se.state === SideEffectState.PLANNED ||
        se.state === SideEffectState.EXECUTING ||
        se.state === SideEffectState.FAILED
    )
  );
  let showInterruptedBanner = $derived(
    thread?.status === ThreadStatus.INTERRUPTED || uncertainEffects.length > 0
  );

  let isPrivateThread = $derived(thread?.visibility === ThreadVisibility.PRIVATE);
  let isRunning = $derived(
    thread?.status === ThreadStatus.RUNNING || runningTurnId !== '' || streamingDelta !== ''
  );

  /** Programmatically scroll the virtualized timeline to a specific sequence number (P21 deep link). */
  export function scrollToSeq(seq: number): boolean {
    const idx = timelineItems.findIndex((ev) => ev.seq === seq);
    if (idx < 0 || !listRef) return false;
    highlightedSeq = seq;
    listRef.scrollToIndex(idx, 'center');
    return true;
  }

  async function loadFromServer(): Promise<void> {
    if (initialData && !api?.loadThread) return;
    loading = true;
    errorText = '';
    try {
      if (api?.loadThread) {
        const data = await api.loadThread(threadId);
        applyData(data);
      } else {
        const threadSvc = auth.guildClient.service(ThreadService);
        const buildSvc = auth.guildClient.service(BuildService);
        const [thResp, histResp, qResp] = await Promise.all([
          threadSvc.getThread(create(GetThreadRequestSchema, { threadId })),
          threadSvc.getHistory(
            create(GetHistoryRequestSchema, {
              thread: threadId,
              beforeSeq: 0n,
              limit: 200
            })
          ),
          buildSvc.listQueue(create(ListQueueRequestSchema, { includeRecent: true }))
        ]);
        const th = thResp.thread;
        if (th) {
          const sortedMsgs = [...histResp.messages].sort((a, b) => Number(a.seq) - Number(b.seq));
          const timeline: ThreadTimelineEvent[] = sortedMsgs.map((m) => ({
            id: m.id,
            seq: Number(m.seq),
            kind: 'message',
            message: m,
            at: Number(m.createdAt)
          }));
          applyData({
            thread: th,
            events: timeline,
            queued: sortedMsgs.filter((m) => m.state === MessageState.QUEUED),
            catchUp: thResp.catchUp ?? null,
            decisions: thResp.decisions,
            jobs: qResp.jobs.filter((j) => j.threadId === threadId),
            activeBackend: th.backendOverride
          });
        }
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      loading = false;
    }
  }

  onMount(() => {
    void outbox.hydrate();
    if (!initialData) {
      void loadFromServer();
    }
    const handleOnline = () => {
      void flushPendingOutbox();
    };
    const handleVisibility = () => {
      if (typeof document !== 'undefined' && document.visibilityState === 'visible') {
        void flushPendingOutbox();
      }
    };
    if (typeof window !== 'undefined') {
      window.addEventListener('online', handleOnline);
    }
    if (typeof document !== 'undefined') {
      document.addEventListener('visibilitychange', handleVisibility);
    }
    return () => {
      if (typeof window !== 'undefined') {
        window.removeEventListener('online', handleOnline);
      }
      if (typeof document !== 'undefined') {
        document.removeEventListener('visibilitychange', handleVisibility);
      }
    };
  });

  // Honor `?seq=<n>` deep-link target once items and WindowedList are mounted.
  let appliedInitialSeq = $state<number | null>(null);
  $effect(() => {
    if (initialSeq !== null && initialSeq !== appliedInitialSeq && timelineItems.length > 0 && listRef) {
      appliedInitialSeq = initialSeq;
      void tick().then(() => {
        scrollToSeq(initialSeq);
      });
    }
  });

  async function deliverSingleMessage(entry: {
    clientMsgId: string;
    text: string;
    mode: OutboxMessageMode;
    replyToId: string;
  }): Promise<void> {
    if (entry.mode === 'comment') {
      if (api?.addComment) {
        await api.addComment({
          threadId,
          clientMsgId: entry.clientMsgId,
          text: entry.text,
          replyToId: entry.replyToId
        });
      } else {
        const threadSvc = auth.guildClient.service(ThreadService);
        await threadSvc.addComment(
          create(AddCommentRequestSchema, {
            idempotencyKey: entry.clientMsgId,
            threadId,
            clientMsgId: entry.clientMsgId,
            text: entry.text,
            replyToId: entry.replyToId
          })
        );
      }
      return;
    }

    const protoMode = entry.mode === 'steer' ? MessageMode.STEER : MessageMode.QUEUE;
    if (api?.sendMessage) {
      const created = await api.sendMessage({
        threadId,
        clientMsgId: entry.clientMsgId,
        text: entry.text,
        mode: protoMode,
        replyToId: entry.replyToId
      });
      if (created && entry.mode === 'queue') {
        queued = [...queued, created];
      }
      return;
    }

    const threadSvc = auth.guildClient.service(ThreadService);
    const resp = await threadSvc.sendMessage(
      create(SendMessageRequestSchema, {
        thread: threadId,
        clientMsgId: entry.clientMsgId,
        text: entry.text,
        mode: protoMode,
        replyToId: entry.replyToId
      })
    );
    if (resp.message) {
      if (resp.message.state === MessageState.QUEUED) {
        queued = [...queued, resp.message];
      }
      events = [
        ...events,
        {
          id: resp.message.id,
          seq: Number(resp.message.seq),
          kind: 'message',
          message: resp.message,
          at: Number(resp.message.createdAt)
        }
      ];
    }
  }

  async function handleSend(ev: SubmitEvent): Promise<void> {
    ev.preventDefault();
    const trimmed = composerText.trim();
    if (!trimmed || sending) return;

    const clientMsgId = createIdempotencyKey();
    const mode = composerMode;
    const isOffline = typeof navigator !== 'undefined' && navigator.onLine === false;

    if (isOffline) {
      await outbox.enqueue({ threadId, text: trimmed, mode, clientMsgId });
      composerText = '';
      statusMessage = copyOf(locale, 'queuedOffline');
      return;
    }

    sending = true;
    errorText = '';
    try {
      await deliverSingleMessage({ clientMsgId, text: trimmed, mode, replyToId: '' });
      composerText = '';
    } catch (err) {
      // Queue into offline outbox so no typed message is lost on disconnect (Dev Plan §11.5).
      await outbox.enqueue({ threadId, text: trimmed, mode, clientMsgId });
      composerText = '';
      errorText = parseGuildError(err).message;
    } finally {
      sending = false;
    }
  }

  async function flushPendingOutbox(): Promise<void> {
    if (threadOutbox.length === 0) return;
    await outbox.flush(async (entry: OutboxEntry) => {
      await deliverSingleMessage({
        clientMsgId: entry.clientMsgId,
        text: entry.text,
        mode: entry.mode,
        replyToId: entry.replyToId
      });
    }, threadId);
  }

  function startEditQueued(msg: Message): void {
    editingQueuedId = msg.id;
    editingQueuedText = msg.text;
  }

  async function saveEditQueued(messageId: string): Promise<void> {
    const trimmed = editingQueuedText.trim();
    if (!trimmed) return;
    errorText = '';
    try {
      if (api?.editQueuedMessage) {
        await api.editQueuedMessage(messageId, trimmed);
      } else {
        const threadSvc = auth.guildClient.service(ThreadService);
        await threadSvc.editQueuedMessage(
          create(EditQueuedMessageRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            messageId,
            text: trimmed
          })
        );
      }
      queued = queued.map((m) => (m.id === messageId ? { ...m, text: trimmed } : m));
      editingQueuedId = '';
      editingQueuedText = '';
    } catch (err) {
      errorText = parseGuildError(err).message;
    }
  }

  async function handleWithdrawQueued(messageId: string): Promise<void> {
    errorText = '';
    try {
      if (api?.withdrawQueuedMessage) {
        await api.withdrawQueuedMessage(messageId);
      } else {
        const threadSvc = auth.guildClient.service(ThreadService);
        await threadSvc.withdrawQueuedMessage(
          create(WithdrawQueuedMessageRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            messageId
          })
        );
      }
      queued = queued.filter((m) => m.id !== messageId);
    } catch (err) {
      errorText = parseGuildError(err).message;
    }
  }

  async function handleStopTurn(): Promise<void> {
    errorText = '';
    try {
      if (api?.stopTurn) {
        await api.stopTurn(threadId, runningTurnId);
      } else {
        const threadSvc = auth.guildClient.service(ThreadService);
        await threadSvc.stopTurn(
          create(StopTurnRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            threadId,
            turnId: runningTurnId
          })
        );
      }
      runningTurnId = '';
      streamingDelta = '';
    } catch (err) {
      errorText = parseGuildError(err).message;
    }
  }

  async function handleResolveSideEffect(se: SideEffect, action: SideEffectAction): Promise<void> {
    errorText = '';
    try {
      if (api?.resolveSideEffect) {
        await api.resolveSideEffect(se.id, action);
      } else {
        const threadSvc = auth.guildClient.service(ThreadService);
        await threadSvc.resolveSideEffect(
          create(ResolveSideEffectRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            id: se.id,
            action
          })
        );
      }
      const nextState =
        action === SideEffectAction.CHECKED_DONE
          ? SideEffectState.CONFIRMED
          : action === SideEffectAction.DISCARD
            ? SideEffectState.DISCARDED
            : SideEffectState.PLANNED;
      sideEffects = sideEffects.map((item) =>
        item.id === se.id ? { ...item, state: nextState } : item
      );
    } catch (err) {
      errorText = parseGuildError(err).message;
    }
  }

  async function handleContinue(): Promise<void> {
    errorText = '';
    try {
      if (api?.continueThread) {
        await api.continueThread(threadId);
      } else {
        const threadSvc = auth.guildClient.service(ThreadService);
        await threadSvc.continue(
          create(ContinueRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            thread: threadId
          })
        );
      }
      if (thread) {
        thread = { ...thread, status: ThreadStatus.RUNNING };
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    }
  }

  async function handleRestart(): Promise<void> {
    errorText = '';
    try {
      if (api?.restartThread) {
        await api.restartThread(threadId);
      } else {
        const threadSvc = auth.guildClient.service(ThreadService);
        await threadSvc.restart(
          create(RestartRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            thread: threadId
          })
        );
      }
      if (thread) {
        thread = { ...thread, status: ThreadStatus.RUNNING };
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    }
  }

  async function saveCatchUp(): Promise<void> {
    if (!catchUpDraft.trim()) return;
    const expectedVersion = Number(catchUp?.version ?? 0n);
    try {
      if (api?.editCatchUp) {
        await api.editCatchUp(threadId, catchUpDraft.trim(), expectedVersion);
      } else {
        const threadSvc = auth.guildClient.service(ThreadService);
        const resp = await threadSvc.editCatchUpCard(
          create(EditCatchUpCardRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            threadId,
            text: catchUpDraft.trim(),
            expectedVersion: BigInt(expectedVersion)
          })
        );
        if (resp.card) catchUp = resp.card;
      }
      if (catchUp) {
        catchUp = { ...catchUp, text: catchUpDraft.trim(), version: BigInt(expectedVersion + 1) };
      }
      editingCatchUp = false;
    } catch (err) {
      errorText = parseGuildError(err).message;
    }
  }

  async function handleReact(messageId: string, emoji: string): Promise<void> {
    try {
      if (api?.react) {
        await api.react(messageId, emoji);
      } else {
        const threadSvc = auth.guildClient.service(ThreadService);
        await threadSvc.react(
          create(ReactRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            messageId,
            emoji,
            remove: false
          })
        );
      }
      statusMessage = `${emoji}`;
    } catch (err) {
      errorText = parseGuildError(err).message;
    }
  }

  async function handlePinDecision(msg: Message): Promise<void> {
    try {
      if (api?.pinDecision) {
        await api.pinDecision(threadId, msg.id, msg.text.slice(0, 120), '');
      } else {
        const threadSvc = auth.guildClient.service(ThreadService);
        const resp = await threadSvc.pinDecision(
          create(PinDecisionRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            threadId,
            messageId: msg.id,
            what: msg.text.slice(0, 120),
            why: ''
          })
        );
        if (resp.decision) decisions = [...decisions, resp.decision];
      }
      statusMessage = copyOf(locale, 'pinDecision');
    } catch (err) {
      errorText = parseGuildError(err).message;
    }
  }

  async function handleTagAll(): Promise<void> {
    try {
      if (api?.tagMembers) {
        await api.tagMembers(threadId, [], true);
      } else {
        const threadSvc = auth.guildClient.service(ThreadService);
        await threadSvc.tag(
          create(TagRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            thread: threadId,
            memberIds: [],
            all: true,
            messageId: activeMessageId
          })
        );
      }
      statusMessage = copyOf(locale, 'tagMembers');
    } catch (err) {
      errorText = parseGuildError(err).message;
    }
  }

  async function handleBranchFrom(seq: number): Promise<void> {
    const title = `${thread?.title || threadId} (branch #${seq})`;
    try {
      if (api?.branchThread) {
        await api.branchThread(threadId, seq, title);
      } else {
        const threadSvc = auth.guildClient.service(ThreadService);
        await threadSvc.branchThread(
          create(BranchThreadRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            fromThread: threadId,
            fromSeq: BigInt(seq),
            title,
            visibility: thread?.visibility ?? ThreadVisibility.SHARED
          })
        );
      }
      statusMessage = copyOf(locale, 'branchFromHere');
    } catch (err) {
      errorText = parseGuildError(err).message;
    }
  }

  async function handleSignOff(req: SignOffRequest, decision: SignOffDecision): Promise<void> {
    try {
      if (api?.signOffRelease) {
        await api.signOffRelease(req.requestId, decision);
      } else {
        const threadSvc = auth.guildClient.service(ThreadService);
        await threadSvc.signOffRelease(
          create(SignOffReleaseRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            requestId: req.requestId,
            decision,
            note: ''
          })
        );
      }
      signoffs = signoffs.map((s) =>
        s.requestId === req.requestId
          ? {
              ...s,
              state:
                decision === SignOffDecision.SIGN_OFF
                  ? SignOffState.SIGNED_OFF
                  : SignOffState.DECLINED
            }
          : s
      );
    } catch (err) {
      errorText = parseGuildError(err).message;
    }
  }

  function formatWaitNotice(w: ThreadWaitNotice, loc: Locale): string {
    if (w.reason === 'memory') {
      return t('turn.wait.memory', { minutes: w.minutes ?? 2 });
    }
    if (w.reason === 'heavy_window') {
      const end = w.end || hubSnap.status?.window?.end || '—';
      const countdown = formatRemainingCountdown(w.countdownMs ?? 900_000, loc);
      return t('turn.wait.heavyWindow', { end, countdown });
    }
    if (w.reason === 'heavy_window_manual') {
      return t('turn.wait.heavyWindowManual', { name: w.startedByName || 'Admin' });
    }
    if (w.reason === 'shared_slot') {
      return t('turn.wait.sharedSlot', { backend: w.backend || 'Codex' });
    }
    return t('turn.wait.agentSlot', { n: w.nAhead ?? 1 });
  }

  function rowToneClass(ev: ThreadTimelineEvent): string {
    if (ev.kind === 'wait') return 'gh-tl-row--warning';
    if (ev.kind === 'streaming') return 'gh-tl-row--ai';
    if (ev.kind === 'message') {
      if (ev.message?.kind === MessageKind.AGENT) return 'gh-tl-row--ai';
      if (ev.message?.kind === MessageKind.COMMENT) return 'gh-tl-row--comment';
      if (ev.message?.kind === MessageKind.SYSTEM) return 'gh-tl-row--system';
    }
    return '';
  }
</script>

<section class="gh-page gh-thread-page" aria-labelledby="p05-thread-title" data-testid="page-p05-thread">
  <!-- Compact thread header -->
  <header class="gh-card gh-thread-head">
    <div class="gh-row gh-row--between">
      <div class="gh-row">
        {#if isPrivateThread}
          <span class="gh-chip gh-chip--ai" data-testid="thread-private-badge">
            <Icon name="lock" size="sm" />
            <span>{t('thread.visibility.private')}</span>
          </span>
        {:else}
          <span class="gh-chip">{t('thread.visibility.shared')}</span>
        {/if}
        <h1 id="p05-thread-title" class="gh-thread-head__title">
          {thread?.title || threadId}
        </h1>
        {#if isCoderBackend(activeBackend)}
          <span class="gh-chip gh-chip--ai" data-testid="thread-coder-chip">
            {copyOf(locale, 'coderChip')} · {activeBackend}
          </span>
        {/if}
      </div>

      <div class="gh-row">
        <span class="gh-meta">{timelineItems.length} {copyOf(locale, 'eventsCount')}</span>
        <button
          type="button"
          class="gh-btn gh-btn--sm"
          onclick={handleTagAll}
          data-testid="thread-tag-btn"
        >
          {copyOf(locale, 'tagMembers')}
        </button>
        <button
          type="button"
          class="gh-btn gh-btn--sm"
          onclick={() => (drawerOpen = !drawerOpen)}
          data-testid="thread-drawer-toggle"
        >
          {copyOf(locale, 'drawerOpen')}
        </button>
      </div>
    </div>

    {#if thread}
      <div class="gh-row gh-meta">
        {#if thread.projectId}
          <a class="gh-link" href={`${baseHref}/projects/${thread.projectId}`}>{thread.projectId}</a>
        {/if}
        {#if thread.branch}
          <span class="gh-mono">{thread.branch}</span>
        {/if}
        {#if thread.budgetCapMicro !== undefined}
          <span>{t('budget.scope.thread')}: {formatBudgetCap(thread.budgetCapMicro, locale)}</span>
        {/if}
        {#if highlightedSeq !== null}
          <span class="gh-chip gh-chip--brand" data-testid="thread-seq-pill">
            {copyOf(locale, 'jumpToSeq')} #{highlightedSeq}
          </span>
        {/if}
      </div>
    {/if}
  </header>

  <!-- Dynamic window banner (R48: zero hardcoded times) -->
  {#if hubSnap.windowBanner}
    {@const wb = hubSnap.windowBanner}
    {@const countdown = formatRemainingCountdown(wb.remainingMs, locale)}
    <div class="gh-card gh-card--warning" role="status" data-testid="thread-window-banner">
      <div class="gh-row">
        <Icon name="exclusive-window" size="sm" />
        <span>
          {#if wb.phase === 'during'}
            {t('turn.wait.heavyWindow', { end: wb.end, countdown })}
          {:else}
            {t('window.banner.beforeTurns', { start: wb.start, end: wb.end, countdown })}
          {/if}
        </span>
      </div>
    </div>
  {/if}

  <!-- Collapsible Catch-up card -->
  <section class="gh-card gh-card--tinted" data-testid="thread-catchup-card">
    <div class="gh-row gh-row--between">
      <button
        type="button"
        class="gh-btn gh-btn--ghost gh-btn--sm"
        aria-expanded={catchUpOpen}
        onclick={() => (catchUpOpen = !catchUpOpen)}
        data-testid="thread-catchup-toggle"
      >
        <Icon name="brief" size="sm" />
        <span>{copyOf(locale, 'catchUpTitle')}</span>
        <span>({catchUpOpen ? copyOf(locale, 'catchUpCollapse') : copyOf(locale, 'catchUpExpand')})</span>
      </button>
      {#if catchUp}
        <span class="gh-meta">#{String(catchUp.coversUpToSeq)}</span>
      {/if}
    </div>

    {#if catchUpOpen}
      {#if editingCatchUp}
        <div class="gh-stack">
          <textarea class="gh-textarea" rows="3" bind:value={catchUpDraft}></textarea>
          <div class="gh-row">
            <button type="button" class="gh-btn gh-btn--primary gh-btn--sm" onclick={saveCatchUp}>
              {t('common.save')}
            </button>
            <button type="button" class="gh-btn gh-btn--sm" onclick={() => (editingCatchUp = false)}>
              {t('common.cancel')}
            </button>
          </div>
        </div>
      {:else}
        <p class="gh-catchup-text">{catchUp?.text || copyOf(locale, 'catchUpEmpty')}</p>
        <div class="gh-row">
          <button
            type="button"
            class="gh-btn gh-btn--sm"
            onclick={() => {
              catchUpDraft = catchUp?.text ?? '';
              editingCatchUp = true;
            }}
          >
            {copyOf(locale, 'catchUpEdit')}
          </button>
        </div>
      {/if}
    {/if}
  </section>

  <!-- Interrupted banner: Confirmed vs Uncertain side effects + Continue / Restart (Master Plan 11.3–11.4) -->
  {#if showInterruptedBanner}
    <section class="gh-card gh-card--critical" role="alert" data-testid="thread-interrupted-banner">
      <div class="gh-row gh-row--between">
        <div class="gh-row">
          <Icon name="alert-warning" size="sm" />
          <strong>{copyOf(locale, 'interruptedTitle')}</strong>
        </div>
        <div class="gh-row">
          <button
            type="button"
            class="gh-btn gh-btn--primary gh-btn--sm"
            onclick={handleContinue}
            data-testid="interrupted-continue-btn"
          >
            {t('thread.composer.continue')}
          </button>
          <button
            type="button"
            class="gh-btn gh-btn--sm"
            onclick={handleRestart}
            data-testid="interrupted-restart-btn"
          >
            {copyOf(locale, 'restartThread')}
          </button>
        </div>
      </div>
      <p class="gh-meta">{copyOf(locale, 'interruptedBody')}</p>

      {#if confirmedEffects.length > 0}
        <div class="gh-stack" data-testid="interrupted-confirmed-list">
          <strong class="gh-meta">{copyOf(locale, 'confirmedSideEffects')}</strong>
          {#each confirmedEffects as se (se.id)}
            <div class="gh-row gh-row--between">
              <span class="gh-mono">{se.kind}: {se.target}</span>
              <span class="gh-chip gh-chip--success">{copyOf(locale, 'sideEffectCheck')}</span>
            </div>
          {/each}
        </div>
      {/if}

      {#if uncertainEffects.length > 0}
        <div class="gh-stack" data-testid="interrupted-uncertain-list">
          <strong class="gh-meta">{copyOf(locale, 'uncertainSideEffects')}</strong>
          {#each uncertainEffects as se (se.id)}
            <div class="gh-side-effect-row" data-testid="uncertain-side-effect">
              <div class="gh-stack">
                <span class="gh-mono">{se.kind}: {se.target}</span>
                {#if se.result}
                  <span class="gh-meta">{se.result}</span>
                {/if}
              </div>
              <div class="gh-row">
                <button
                  type="button"
                  class="gh-btn gh-btn--sm"
                  onclick={() => handleResolveSideEffect(se, SideEffectAction.CHECKED_DONE)}
                  data-testid="se-action-check"
                >
                  {copyOf(locale, 'sideEffectCheck')}
                </button>
                <button
                  type="button"
                  class="gh-btn gh-btn--sm"
                  onclick={() => handleResolveSideEffect(se, SideEffectAction.RUN_AGAIN)}
                  data-testid="se-action-run-again"
                >
                  {copyOf(locale, 'sideEffectRunAgain')}
                </button>
                <button
                  type="button"
                  class="gh-btn gh-btn--danger gh-btn--sm"
                  onclick={() => handleResolveSideEffect(se, SideEffectAction.DISCARD)}
                  data-testid="se-action-discard"
                >
                  {copyOf(locale, 'sideEffectDiscard')}
                </button>
              </div>
            </div>
          {/each}
        </div>
      {/if}
    </section>
  {/if}

  {#if errorText}
    <div class="gh-card gh-card--critical" role="alert">
      <div class="gh-row gh-row--between">
        <span>{errorText}</span>
        <button type="button" class="gh-btn gh-btn--sm" onclick={() => (errorText = '')}>
          {t('common.close')}
        </button>
      </div>
    </div>
  {/if}

  {#if statusMessage}
    <div class="gh-meta" role="status">{statusMessage}</div>
  {/if}

  <!-- Virtualized Timeline (WindowedList guarantees <= 1,500 DOM nodes even at 10,000 events) -->
  {#if loading && timelineItems.length === 0}
    <div class="gh-empty">{t('common.loading')}</div>
  {:else}
    <WindowedList
      bind:this={listRef}
      items={timelineItems}
      estimatedItemHeight={84}
      overscan={4}
      {viewportHeight}
      itemKey={(ev) => ev.id}
      ariaLabel={t('page.p05.title')}
      class="gh-thread-timeline"
    >
      {#snippet children(ev)}
        <article
          class="gh-tl-row {rowToneClass(ev)}"
          class:gh-tl-row--highlighted={highlightedSeq === ev.seq}
          data-seq={ev.seq}
          data-highlighted={highlightedSeq === ev.seq ? 'true' : undefined}
        >
          {#if ev.kind === 'message' && ev.message}
            {@const m = ev.message}
            <div class="gh-tl-meta">
              <strong>
                {#if m.kind === MessageKind.AGENT}
                  {isCoderBackend(activeBackend) ? copyOf(locale, 'coderChip') : copyOf(locale, 'hermesChip')}
                {:else if m.kind === MessageKind.SYSTEM}
                  {copyOf(locale, 'systemBadge')}
                {:else}
                  {m.senderId || 'Member'}
                {/if}
              </strong>
              <span class="gh-meta">#{ev.seq}</span>
              {#if m.kind === MessageKind.COMMENT}
                <span class="gh-chip gh-chip--comment">{copyOf(locale, 'commentBadge')}</span>
              {/if}
              {#if m.state === MessageState.WITHDRAWN}
                <span class="gh-chip">{copyOf(locale, 'withdrawnBadge')}</span>
              {/if}
              {#if Number(m.createdAt) > 0}
                <span class="gh-meta">{formatClockTime(Number(m.createdAt), locale, authState.me?.clock24h ?? true)}</span>
              {/if}
            </div>
            <p class="gh-tl-body">{m.text}</p>
            {#if activeMessageId === m.id}
              <div class="gh-row">
                <button type="button" class="gh-btn gh-btn--sm" onclick={() => handleReact(m.id, '👍')}>
                  👍 {copyOf(locale, 'react')}
                </button>
                <button type="button" class="gh-btn gh-btn--sm" onclick={() => handlePinDecision(m)}>
                  {copyOf(locale, 'pinDecision')}
                </button>
                <button type="button" class="gh-btn gh-btn--sm" onclick={() => handleBranchFrom(ev.seq)}>
                  {copyOf(locale, 'branchFromHere')}
                </button>
              </div>
            {:else}
              <button
                type="button"
                class="gh-tl-action-toggle"
                onclick={() => (activeMessageId = m.id)}
              >
                ···
              </button>
            {/if}
          {:else if ev.kind === 'streaming'}
            <div class="gh-tl-meta">
              <strong>
                {isCoderBackend(ev.backend) ? copyOf(locale, 'coderChip') : copyOf(locale, 'hermesChip')}
              </strong>
              <span class="gh-chip gh-chip--ai">{copyOf(locale, 'streamingLabel')}</span>
            </div>
            <p class="gh-tl-body" data-testid="streaming-delta">{ev.streamText}</p>
          {:else if ev.kind === 'tool' && ev.tool}
            <div class="gh-tl-meta">
              <strong>{copyOf(locale, 'toolCallLabel')}: {ev.tool.tool}</strong>
              <span class="gh-chip">{ev.tool.state}</span>
              <span class="gh-meta">#{ev.seq}</span>
            </div>
            <p class="gh-tl-body gh-mono">{ev.tool.title}{ev.tool.outputSummary ? ` · ${ev.tool.outputSummary}` : ''}</p>
          {:else if ev.kind === 'wait' && ev.wait}
            <div class="gh-tl-meta">
              <strong>{copyOf(locale, 'systemBadge')}</strong>
              <span class="gh-meta">#{ev.seq}</span>
            </div>
            <p class="gh-tl-body" data-testid="timeline-wait-notice">{formatWaitNotice(ev.wait, locale)}</p>
          {:else if ev.kind === 'pr_commit' && ev.prCommit}
            <div class="gh-tl-meta">
              <strong>{copyOf(locale, 'prCommitCard')}</strong>
              {#if ev.prCommit.prNumber}
                <span class="gh-chip gh-chip--brand">PR #{ev.prCommit.prNumber}</span>
              {/if}
              {#if ev.prCommit.sha}
                <span class="gh-meta gh-mono">{ev.prCommit.sha.slice(0, 8)}</span>
              {/if}
              <span class="gh-meta">#{ev.seq}</span>
            </div>
            <p class="gh-tl-body">{ev.prCommit.title}</p>
          {:else if ev.kind === 'build_job' && ev.job}
            <div class="gh-tl-meta">
              <strong>{ev.job.title || ev.job.id}</strong>
              <span class="gh-chip">{formatRouteLabel(ev.job.route, locale)}</span>
              <span class="gh-meta">#{ev.seq}</span>
            </div>
            <p class="gh-tl-body">{ev.job.summary || ev.job.cmd}</p>
          {/if}
        </article>
      {/snippet}
    </WindowedList>
  {/if}

  <!-- Queued messages tray with Edit & Withdraw -->
  {#if queued.length > 0}
    <section class="gh-card gh-card--tinted" data-testid="thread-queued-list">
      <h2 class="gh-section-heading">
        <span>{copyOf(locale, 'queuedMessagesTitle')} ({queued.length})</span>
      </h2>
      <div class="gh-stack">
        {#each queued as qm (qm.id)}
          <div class="gh-queued-item" data-testid="queued-message-row">
            {#if editingQueuedId === qm.id}
              <div class="gh-stack">
                <input
                  type="text"
                  class="gh-input"
                  bind:value={editingQueuedText}
                  data-testid="queued-edit-input"
                />
                <div class="gh-row">
                  <button
                    type="button"
                    class="gh-btn gh-btn--primary gh-btn--sm"
                    onclick={() => saveEditQueued(qm.id)}
                    data-testid="queued-save-btn"
                  >
                    {copyOf(locale, 'saveEdit')}
                  </button>
                  <button
                    type="button"
                    class="gh-btn gh-btn--sm"
                    onclick={() => (editingQueuedId = '')}
                  >
                    {t('common.cancel')}
                  </button>
                </div>
              </div>
            {:else}
              <div class="gh-row gh-row--between">
                <span>{qm.text}</span>
                <div class="gh-row">
                  <button
                    type="button"
                    class="gh-btn gh-btn--sm"
                    onclick={() => startEditQueued(qm)}
                    data-testid="queued-edit-btn"
                  >
                    {t('common.edit')}
                  </button>
                  <button
                    type="button"
                    class="gh-btn gh-btn--danger gh-btn--sm"
                    onclick={() => handleWithdrawQueued(qm.id)}
                    data-testid="queued-withdraw-btn"
                  >
                    {copyOf(locale, 'withdraw')}
                  </button>
                </div>
              </div>
            {/if}
          </div>
        {/each}
      </div>
    </section>
  {/if}

  <!-- Offline outbox queue indicator -->
  {#if threadOutbox.length > 0}
    <section class="gh-card gh-card--warning" data-testid="thread-outbox-tray">
      <div class="gh-row gh-row--between">
        <span>{copyOf(locale, 'queuedOffline')} ({threadOutbox.length})</span>
        <button type="button" class="gh-btn gh-btn--sm" onclick={flushPendingOutbox}>
          {copyOf(locale, 'flushOutbox')}
        </button>
      </div>
    </section>
  {/if}

  <!-- Composer: Queue / Steer / Comment toggle + Stop button -->
  <form class="gh-card gh-composer" onsubmit={handleSend} data-testid="thread-composer">
    <div class="gh-row gh-row--between">
      <div class="gh-row" role="radiogroup" aria-label="Message mode">
        <button
          type="button"
          class="gh-tab"
          class:gh-tab--active={composerMode === 'queue'}
          data-testid="composer-mode-queue"
          onclick={() => (composerMode = 'queue')}
        >
          {copyOf(locale, 'composerModeQueue')}
        </button>
        <button
          type="button"
          class="gh-tab"
          class:gh-tab--active={composerMode === 'steer'}
          data-testid="composer-mode-steer"
          onclick={() => (composerMode = 'steer')}
        >
          {t('thread.composer.steer')}
        </button>
        <button
          type="button"
          class="gh-tab"
          class:gh-tab--active={composerMode === 'comment'}
          data-testid="composer-mode-comment"
          onclick={() => (composerMode = 'comment')}
        >
          {copyOf(locale, 'composerModeComment')}
        </button>
      </div>

      {#if isRunning}
        <button
          type="button"
          class="gh-btn gh-btn--danger gh-btn--sm"
          onclick={handleStopTurn}
          data-testid="composer-stop-btn"
        >
          {t('thread.composer.stop')}
        </button>
      {/if}
    </div>

    <div class="gh-composer__row">
      <textarea
        class="gh-textarea"
        rows="2"
        placeholder={t('thread.composer.placeholder')}
        bind:value={composerText}
        data-testid="composer-input"
      ></textarea>
      <button
        type="submit"
        class="gh-btn gh-btn--primary"
        disabled={sending || !composerText.trim()}
        data-testid="composer-send-btn"
      >
        {composerMode === 'steer' ? t('thread.composer.steer') : t('thread.composer.send')}
      </button>
    </div>
  </form>

  <!-- Tabbed mobile drawer: Live run / Branch & lock / Files / Build queue / Work Order / Feishu sync -->
  {#if drawerOpen}
    <div class="gh-modal-backdrop" role="presentation">
      <div class="gh-modal" role="dialog" aria-modal="true" aria-label={copyOf(locale, 'drawerTitle')} data-testid="thread-drawer">
        <div class="gh-row gh-row--between">
          <h2 class="gh-section-heading">{copyOf(locale, 'drawerTitle')}</h2>
          <button type="button" class="gh-btn gh-btn--sm" onclick={() => (drawerOpen = false)}>
            {t('common.close')}
          </button>
        </div>

        <div class="gh-tabs" role="tablist">
          {#each [
            { id: 'live', label: copyOf(locale, 'drawerTabLive') },
            { id: 'branch', label: copyOf(locale, 'drawerTabBranch') },
            { id: 'files', label: copyOf(locale, 'drawerTabFiles') },
            { id: 'queue', label: copyOf(locale, 'drawerTabQueue') },
            { id: 'workorder', label: copyOf(locale, 'drawerTabWorkOrder') },
            { id: 'feishu', label: copyOf(locale, 'drawerTabFeishu') }
          ] as tab (tab.id)}
            <button
              type="button"
              role="tab"
              aria-selected={drawerTab === tab.id}
              class="gh-tab"
              class:gh-tab--active={drawerTab === tab.id}
              data-testid={`drawer-tab-${tab.id}`}
              onclick={() => (drawerTab = tab.id as DrawerTab)}
            >
              {tab.label}
            </button>
          {/each}
        </div>

        {#if drawerTab === 'live'}
          <div class="gh-stack">
            {#if isRunning}
              <div class="gh-row">
                <span class="gh-chip gh-chip--ai">{activeBackend || 'Hermes'}</span>
                <span class="gh-meta">{runningTurnId}</span>
              </div>
              {#each planSteps as step, i (i)}
                <div class="gh-row gh-row--between">
                  <span>{step.title}</span>
                  <span class="gh-chip">{step.state}</span>
                </div>
              {/each}
            {:else}
              <p class="gh-meta">{copyOf(locale, 'drawerEmptyLive')}</p>
            {/if}
          </div>
        {:else if drawerTab === 'branch'}
          <div class="gh-stack">
            <div class="gh-row gh-row--between">
              <span class="gh-mono">{thread?.branch || '—'}</span>
              <button
                type="button"
                class="gh-btn gh-btn--sm"
                onclick={() => handleBranchFrom(Number(thread?.lastSeq ?? 0n))}
              >
                {copyOf(locale, 'branchFromHere')}
              </button>
            </div>
            {#if locks.length === 0}
              <p class="gh-meta">{copyOf(locale, 'noBranchLocks')}</p>
            {:else}
              {#each locks as lk (lk.resource)}
                <div class="gh-row gh-row--between">
                  <span class="gh-mono">{lk.resource}</span>
                  <span class="gh-chip">{lk.state} · {lk.holder}</span>
                </div>
              {/each}
            {/if}
          </div>
        {:else if drawerTab === 'files'}
          <div class="gh-stack">
            {#if filesChanged.length === 0}
              <p class="gh-meta">{copyOf(locale, 'drawerEmptyFiles')}</p>
            {:else}
              {#each filesChanged as fc (fc.path)}
                <div class="gh-row gh-row--between">
                  <span class="gh-mono">{fc.path}</span>
                  <span class="gh-meta">+{fc.additions} / -{fc.deletions}</span>
                </div>
              {/each}
            {/if}
          </div>
        {:else if drawerTab === 'queue'}
          <div class="gh-stack">
            {#if jobs.length === 0 && signoffs.length === 0}
              <p class="gh-meta">{copyOf(locale, 'drawerEmptyQueue')}</p>
            {:else}
              {#each jobs as j (j.id)}
                <div class="gh-row gh-row--between">
                  <strong>{j.title || j.id}</strong>
                  <span class="gh-chip">{formatRouteLabel(j.route, locale)}</span>
                </div>
              {/each}
              {#each signoffs as req (req.requestId)}
                <div class="gh-card gh-card--tinted">
                  <strong>{req.appKey} {req.version}</strong>
                  {#if req.state === SignOffState.PENDING}
                    <div class="gh-row">
                      <button
                        type="button"
                        class="gh-btn gh-btn--primary gh-btn--sm"
                        onclick={() => handleSignOff(req, SignOffDecision.SIGN_OFF)}
                      >
                        {t('thread.signoff.action')}
                      </button>
                      <button
                        type="button"
                        class="gh-btn gh-btn--danger gh-btn--sm"
                        onclick={() => handleSignOff(req, SignOffDecision.DECLINE)}
                      >
                        {t('thread.signoff.decline')}
                      </button>
                    </div>
                  {/if}
                </div>
              {/each}
            {/if}
          </div>
        {:else if drawerTab === 'workorder'}
          <div class="gh-stack">
            {#if decisions.length === 0}
              <p class="gh-meta">{copyOf(locale, 'drawerEmptyWorkOrder')}</p>
            {:else}
              {#each decisions as d (d.id)}
                <div class="gh-card gh-card--tinted">
                  <strong>{d.what}</strong>
                  {#if d.why}
                    <p class="gh-meta">{d.why}</p>
                  {/if}
                </div>
              {/each}
            {/if}
          </div>
        {:else if drawerTab === 'feishu'}
          <div class="gh-stack">
            <p class="gh-meta">{copyOf(locale, 'drawerFeishuSyncNote')}</p>
            {#each approvals as ap (ap.id)}
              <div class="gh-row gh-row--between">
                <div class="gh-stack">
                  <strong>{ap.summary}</strong>
                  <span class="gh-meta">{ap.state} · {t('thread.signoff.redLineNote')}</span>
                </div>
                <a class="gh-btn gh-btn--sm" href={ap.feishuUrl} target="_blank" rel="noopener noreferrer">
                  {copyOf(locale, 'openInFeishu')}
                </a>
              </div>
            {/each}
          </div>
        {/if}
      </div>
    </div>
  {/if}
</section>

<style>
  .gh-thread-page {
    gap: var(--gh-space-s3);
  }

  .gh-thread-head {
    padding: var(--gh-space-s3) var(--gh-space-s4);
  }

  .gh-thread-head__title {
    margin: 0;
    font-size: var(--gh-type-title-size);
    line-height: var(--gh-type-title-line-height);
    font-weight: var(--gh-type-title-weight);
    color: var(--gh-color-text-primary);
  }

  .gh-catchup-text {
    margin: 0;
    font-size: var(--gh-type-body-compact-size);
    line-height: var(--gh-type-body-compact-line-height);
    color: var(--gh-color-text-primary);
  }

  .gh-side-effect-row {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: var(--gh-space-s2);
    padding: var(--gh-space-s2);
    border-radius: var(--gh-radius-card);
    background: var(--gh-color-surface-elevated);
    border: 1px solid var(--gh-color-border-default);
  }

  .gh-tl-row {
    padding: var(--gh-space-s2) var(--gh-space-s3);
    border-bottom: 1px solid var(--gh-color-border-subtle);
    background: var(--gh-color-surface-primary);
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s1);
  }

  .gh-tl-row--ai {
    background: var(--gh-color-accent-ai-tint);
  }

  .gh-tl-row--comment {
    background: var(--gh-color-accent-comment-tint);
  }

  .gh-tl-row--warning {
    background: var(--gh-color-status-warning-tint);
  }

  .gh-tl-row--system {
    background: var(--gh-color-surface-secondary);
  }

  .gh-tl-row--highlighted {
    outline: 2px solid var(--gh-color-border-focus);
    outline-offset: -2px;
  }

  .gh-tl-meta {
    display: flex;
    align-items: center;
    gap: var(--gh-space-s2);
    font-size: var(--gh-type-caption-size);
  }

  .gh-tl-body {
    margin: 0;
    font-size: var(--gh-type-body-compact-size);
    line-height: var(--gh-type-body-compact-line-height);
    color: var(--gh-color-text-primary);
    word-break: break-word;
  }

  .gh-tl-action-toggle {
    align-self: flex-end;
    border: none;
    background: transparent;
    color: var(--gh-color-text-muted);
    font-size: var(--gh-type-caption-size);
    cursor: pointer;
    padding: 0 var(--gh-space-s1);
  }

  .gh-queued-item {
    padding: var(--gh-space-s2);
    border-radius: var(--gh-radius-button);
    background: var(--gh-color-surface-primary);
    border: 1px solid var(--gh-color-border-default);
  }

  .gh-composer {
    padding: var(--gh-space-s3);
  }

  .gh-composer__row {
    display: flex;
    gap: var(--gh-space-s2);
    align-items: flex-end;
  }
</style>
