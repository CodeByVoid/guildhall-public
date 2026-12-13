<script lang="ts">
  // P02 Home (Dev Plan §11.1, §14.1, §7.13, R6, R13, R14, R42, R48).
  // Shows greeting, dynamic exclusive-window banner, "My jobs" live strip (state, queue position,
  // route, nullable ETA, dynamic {start}/{end}/{countdown} & manual "Started by" attribution),
  // active threads (shared + own private with lock badge), pending release sign-offs / Feishu
  // red-line approvals (NEVER an Approve button!), and quick New Thread CTA.

  import { create } from '@bufbuild/protobuf';
  import { onMount } from 'svelte';
  import {
    BuildService,
    JobState,
    ListQueueRequestSchema,
    type BuildJob,
    type QueueStatus
  } from '$lib/gen/guildhall/v1/build_pb';
  import {
    ListThreadsRequestSchema,
    SignOffDecision,
    SignOffReleaseRequestSchema,
    SignOffState,
    ThreadService,
    ThreadStatus,
    ThreadVisibility,
    type SignOffRequest,
    type Thread
  } from '$lib/gen/guildhall/v1/thread_pb';
  import { formatClockTime, localeStore, tStore, type Locale } from '$lib/l10n';
  import { createIdempotencyKey, parseGuildError } from '$lib/net';
  import { authStore, hubStatusStore, type AuthStore, type HubStatusStore } from '$lib/state';
  import Icon from '$lib/components/Icon.svelte';
  import { copyOf } from './copy';
  import {
    formatQueuePositionEta,
    formatRemainingCountdown,
    formatRouteLabel,
    formatSigningLabel
  } from './format';
  import './styles.css';

  export interface RedLineApprovalItem {
    readonly id: string;
    readonly title: string;
    readonly status: string;
    readonly feishuUrl: string;
    readonly threadId?: string;
  }

  export interface HomePageData {
    readonly threads: readonly Thread[];
    readonly jobs: readonly BuildJob[];
    readonly queueStatus?: QueueStatus | null;
    readonly signoffs?: readonly SignOffRequest[];
    readonly redLineApprovals?: readonly RedLineApprovalItem[];
  }

  export interface HomePageApi {
    listThreads: () => Promise<readonly Thread[]>;
    listMyJobs: () => Promise<{ jobs: readonly BuildJob[]; status: QueueStatus | null }>;
    signOffRelease?: (requestId: string, decision: SignOffDecision) => Promise<void>;
  }

  interface Props {
    auth?: AuthStore;
    hubStatus?: HubStatusStore;
    initialData?: HomePageData;
    api?: HomePageApi;
    baseHref?: string;
  }

  let {
    auth = authStore,
    hubStatus = hubStatusStore,
    initialData,
    api,
    baseHref = ''
  }: Props = $props();

  let authState = $derived($auth);
  let hubSnap = $derived($hubStatus);
  let locale = $derived($localeStore);
  let t = $derived($tStore);

  let threads = $state<readonly Thread[]>([]);
  let jobs = $state<readonly BuildJob[]>([]);
  let queueStatus = $state<QueueStatus | null>(null);
  let signoffs = $state<readonly SignOffRequest[]>([]);
  let redLineApprovals = $state<readonly RedLineApprovalItem[]>([]);
  let loading = $state(false);
  let errorText = $state('');
  let signingId = $state('');

  $effect(() => {
    if (!initialData) return;
    threads = initialData.threads;
    jobs = initialData.jobs;
    queueStatus = initialData.queueStatus ?? null;
    signoffs = initialData.signoffs ?? [];
    redLineApprovals = initialData.redLineApprovals ?? [];
  });

  function href(path: string): string {
    return `${baseHref}${path}`;
  }

  async function loadHome(): Promise<void> {
    if (initialData && !api) return;
    loading = true;
    errorText = '';
    try {
      if (api) {
        const [th, q] = await Promise.all([api.listThreads(), api.listMyJobs()]);
        threads = th;
        jobs = q.jobs;
        queueStatus = q.status;
      } else {
        const threadSvc = auth.guildClient.service(ThreadService);
        const buildSvc = auth.guildClient.service(BuildService);
        const [thResp, qResp] = await Promise.all([
          threadSvc.listThreads(
            create(ListThreadsRequestSchema, {
              pageSize: 30
            })
          ),
          buildSvc.listQueue(
            create(ListQueueRequestSchema, {
              mineOnly: true,
              includeRecent: false
            })
          )
        ]);
        threads = thResp.threads;
        jobs = qResp.jobs;
        queueStatus = qResp.status ?? null;
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      loading = false;
    }
  }

  onMount(() => {
    if (!initialData) {
      void loadHome();
    }
  });

  async function handleSignOff(req: SignOffRequest, decision: SignOffDecision): Promise<void> {
    signingId = req.requestId;
    errorText = '';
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
    } finally {
      signingId = '';
    }
  }

  function threadStatusLabel(status: ThreadStatus): string {
    switch (status) {
      case ThreadStatus.RUNNING:
        return t('thread.status.running');
      case ThreadStatus.WAITING:
      case ThreadStatus.NEEDS_INPUT:
        return t('thread.status.waitingBuild');
      case ThreadStatus.INTERRUPTED:
        return t('thread.status.interrupted');
      case ThreadStatus.DONE:
        return t('thread.status.done');
      case ThreadStatus.STOPPED:
        return t('thread.status.failed');
      default:
        return t('thread.status.queued');
    }
  }

  function threadStatusChipClass(status: ThreadStatus): string {
    switch (status) {
      case ThreadStatus.RUNNING:
        return 'gh-chip--brand';
      case ThreadStatus.WAITING:
      case ThreadStatus.NEEDS_INPUT:
        return 'gh-chip--warning';
      case ThreadStatus.INTERRUPTED:
      case ThreadStatus.STOPPED:
        return 'gh-chip--critical';
      case ThreadStatus.DONE:
        return 'gh-chip--success';
      default:
        return '';
    }
  }

  function jobStateLabel(state: JobState): string {
    switch (state) {
      case JobState.RUNNING:
      case JobState.PREPARING:
        return t('thread.status.running');
      case JobState.HELD:
        return copyOf(locale, 'held');
      case JobState.SUCCEEDED:
        return t('thread.status.done');
      case JobState.FAILED:
      case JobState.TIMED_OUT:
      case JobState.INTERRUPTED:
      case JobState.CANCELLED:
        return t('thread.status.failed');
      default:
        return t('thread.status.queued');
    }
  }

  function jobStateChipClass(state: JobState): string {
    if (state === JobState.RUNNING || state === JobState.PREPARING) return 'gh-chip--brand';
    if (state === JobState.HELD) return 'gh-chip--warning';
    if (state === JobState.SUCCEEDED) return 'gh-chip--success';
    if (state === JobState.FAILED || state === JobState.INTERRUPTED || state === JobState.TIMED_OUT) {
      return 'gh-chip--critical';
    }
    return 'gh-chip--info';
  }

  function describeJobWait(job: BuildJob, loc: Locale): string {
    const winStart = hubSnap.status?.window?.start || '—';
    if (job.waitingReason === 'heavy_window') {
      return t('job.wait.heavyWindow', { start: winStart });
    }
    if (job.waitingReason === 'memory_hold') {
      return t('job.wait.memoryHold');
    }
    if (job.waitingReason === 'node_offline' || job.waitingReason === 'node') {
      return t('job.wait.node', { name: job.nodeName || job.route?.nodeName || 'node' });
    }
    if (job.waitingReason === 'no_window') {
      return t('job.wait.noWindow');
    }
    if (job.waitingReason) return job.waitingReason;
    return '';
  }

  function manualWindowAttribution(job: BuildJob, loc: Locale): string {
    const mw = job.manualWindow ?? queueStatus?.manualWindow ?? null;
    if (mw && mw.byName) {
      const time = formatClockTime(Number(mw.at), loc, authState.me?.clock24h ?? true);
      const end = hubSnap.status?.window?.end;
      return end
        ? t('window.manual.startedBy', { name: mw.byName, time, end })
        : t('hub.status.window.startedBy', { name: mw.byName, time });
    }
    const win = hubSnap.status?.window;
    if (win?.manual && win.manual_by && win.manual_at) {
      const time = formatClockTime(win.manual_at, loc, authState.me?.clock24h ?? true);
      return t('window.manual.startedBy', { name: win.manual_by, time, end: win.end || '—' });
    }
    return '';
  }

  let displayName = $derived(authState.me?.member?.name || authState.session?.memberId || t('common.appName'));
  let activeThreads = $derived(
    threads.filter((th) => th.status !== ThreadStatus.ARCHIVED)
  );
  let pendingSignoffs = $derived(
    signoffs.filter((s) => s.state === SignOffState.PENDING)
  );
</script>

<section class="gh-page" aria-labelledby="p02-home-title" data-testid="page-p02-home">
  <header class="gh-page-header">
    <div class="gh-page-title-group">
      <Icon name="home" size="lg" />
      <div>
        <h1 id="p02-home-title" class="gh-page-title">
          {t('home.greeting', { name: displayName })}
        </h1>
        <p class="gh-page-subtitle">{t('page.p02.title')}</p>
      </div>
    </div>

    <div class="gh-row">
      <a class="gh-btn gh-btn--primary" href={href('/threads/new')} data-testid="home-new-thread">
        <Icon name="thread" size="sm" />
        <span>{copyOf(locale, 'newThread')}</span>
      </a>
      <a class="gh-btn" href={href('/projects')}>
        <Icon name="projects" size="sm" />
        <span>{t('page.p03.title')}</span>
      </a>
    </div>
  </header>

  {#if hubSnap.windowBanner}
    {@const wb = hubSnap.windowBanner}
    {@const countdown = formatRemainingCountdown(wb.remainingMs, locale)}
    <aside class="gh-card gh-card--warning" role="status" data-testid="home-window-banner">
      <div class="gh-row gh-row--between">
        <div class="gh-row">
          <Icon name="exclusive-window" size="sm" />
          <strong>
            {#if wb.phase === 'during'}
              {t('window.banner.coding', { end: wb.end, countdown })}
            {:else}
              {t('window.banner.before', { start: wb.start, countdown })}
            {/if}
          </strong>
        </div>
        {#if wb.manual && wb.manualBy && wb.manualAt}
          <span class="gh-chip gh-chip--warning" data-testid="home-manual-window">
            {t('hub.status.window.startedBy', {
              name: wb.manualBy,
              time: formatClockTime(wb.manualAt, locale, authState.me?.clock24h ?? true)
            })}
          </span>
        {/if}
      </div>
    </aside>
  {/if}

  {#if errorText}
    <div class="gh-card gh-card--critical" role="alert">
      <div class="gh-row gh-row--between">
        <span>{errorText}</span>
        <button type="button" class="gh-btn gh-btn--sm" onclick={loadHome}>
          {t('common.retry')}
        </button>
      </div>
    </div>
  {/if}

  <!-- My jobs live strip (P02 + R48 + R14) -->
  <section class="gh-card" aria-labelledby="p02-my-jobs-heading" data-testid="home-my-jobs-strip">
    <div class="gh-section-heading">
      <span id="p02-my-jobs-heading" class="gh-row">
        <Icon name="build-queue" size="sm" />
        <span>{copyOf(locale, 'myJobs')}</span>
      </span>
      <a class="gh-link gh-meta" href={href('/runs')}>{t('page.p12.title')}</a>
    </div>

    {#if queueStatus?.paused}
      <p class="gh-meta">
        {t('hub.status.queuePaused', { name: queueStatus.pausedBy || 'Admin' })}
      </p>
    {/if}

    {#if loading && jobs.length === 0}
      <p class="gh-meta">{t('common.loading')}</p>
    {:else if jobs.length === 0}
      <p class="gh-meta">{copyOf(locale, 'myJobsEmpty')}</p>
    {:else}
      <div class="gh-stack">
        {#each jobs as job (job.id)}
          {@const routeText = formatRouteLabel(job.route, locale)}
          {@const waitText = describeJobWait(job, locale)}
          {@const manualText = manualWindowAttribution(job, locale)}
          {@const signText = formatSigningLabel(job.signedWith, locale)}
          <article class="gh-job-row" data-testid="home-job-card">
            <div class="gh-row gh-row--between">
              <div class="gh-row">
                <strong>{job.title || job.id}</strong>
                <span class="gh-chip {jobStateChipClass(job.state)}">
                  {jobStateLabel(job.state)}
                </span>
                <span class="gh-chip" data-testid="job-route-chip">{routeText}</span>
                {#if job.nodeRequired}
                  <span class="gh-chip gh-chip--warning">{t('job.nodeRequired.chip')}</span>
                {/if}
                {#if signText}
                  <span class="gh-chip">{signText}</span>
                {/if}
              </div>

              {#if job.threadId}
                <a class="gh-btn gh-btn--sm" href={href(`/threads/${job.threadId}`)}>
                  {copyOf(locale, 'openThread')}
                </a>
              {/if}
            </div>

            <div class="gh-row gh-meta">
              {#if job.position > 0}
                <span data-testid="job-queue-eta">
                  {formatQueuePositionEta(
                    job.position,
                    job.etaAt !== undefined ? Number(job.etaAt) : null,
                    locale,
                    authState.me?.clock24h ?? true
                  )}
                </span>
              {/if}
              {#if waitText}
                <span data-testid="job-wait-reason">{waitText}</span>
              {/if}
              {#if manualText}
                <span class="gh-chip gh-chip--warning" data-testid="job-manual-attribution">
                  {manualText}
                </span>
              {/if}
            </div>
          </article>
        {/each}
      </div>
    {/if}
  </section>

  <!-- Pending release sign-offs & Feishu red-line approvals (R6: NEVER Approve button) -->
  {#if pendingSignoffs.length > 0 || redLineApprovals.length > 0}
    <section class="gh-card" aria-labelledby="p02-signoffs-heading" data-testid="home-signoffs">
      <h2 id="p02-signoffs-heading" class="gh-section-heading">
        <span class="gh-row">
          <Icon name="signing" size="sm" />
          <span>{t('home.pendingSignoffs')}</span>
        </span>
      </h2>

      <div class="gh-stack">
        {#each pendingSignoffs as req (req.requestId)}
          <article class="gh-job-row">
            <div class="gh-row gh-row--between">
              <div class="gh-stack">
                <strong>{req.appKey} · {req.version} ({String(req.buildNumber)})</strong>
                <span class="gh-meta">{t('thread.signoff.status.held')}</span>
              </div>
              <div class="gh-row">
                <button
                  type="button"
                  class="gh-btn gh-btn--primary gh-btn--sm"
                  disabled={signingId === req.requestId}
                  onclick={() => handleSignOff(req, SignOffDecision.SIGN_OFF)}
                >
                  {t('thread.signoff.action')}
                </button>
                <button
                  type="button"
                  class="gh-btn gh-btn--danger gh-btn--sm"
                  disabled={signingId === req.requestId}
                  onclick={() => handleSignOff(req, SignOffDecision.DECLINE)}
                >
                  {t('thread.signoff.decline')}
                </button>
              </div>
            </div>
          </article>
        {/each}

        {#each redLineApprovals as item (item.id)}
          <article class="gh-job-row" data-testid="redline-approval-card">
            <div class="gh-row gh-row--between">
              <div class="gh-stack">
                <strong>{item.title}</strong>
                <span class="gh-meta">
                  {item.status || copyOf(locale, 'redLineStatus')} · {t('thread.signoff.redLineNote')}
                </span>
              </div>
              <a
                class="gh-btn gh-btn--sm"
                href={item.feishuUrl}
                target="_blank"
                rel="noopener noreferrer"
              >
                {copyOf(locale, 'openInFeishu')}
              </a>
            </div>
          </article>
        {/each}
      </div>
    </section>
  {/if}

  <!-- Active threads -->
  <section class="gh-card" aria-labelledby="p02-threads-heading" data-testid="home-active-threads">
    <div class="gh-section-heading">
      <span id="p02-threads-heading" class="gh-row">
        <Icon name="thread" size="sm" />
        <span>{t('home.activeThreads')}</span>
      </span>
      <span class="gh-meta">{activeThreads.length}</span>
    </div>

    {#if loading && activeThreads.length === 0}
      <p class="gh-meta">{t('common.loading')}</p>
    {:else if activeThreads.length === 0}
      <div class="gh-empty">{t('home.empty')}</div>
    {:else}
      <div class="gh-stack">
        {#each activeThreads as thread (thread.id)}
          {@const isPrivate = thread.visibility === ThreadVisibility.PRIVATE}
          <a
            class="gh-thread-row"
            href={href(`/threads/${thread.id}`)}
            data-testid="home-thread-item"
          >
            <div class="gh-row gh-row--between">
              <div class="gh-row">
                {#if isPrivate}
                  <span class="gh-chip gh-chip--ai" data-testid="private-lock-badge">
                    <Icon name="lock" size="sm" />
                    <span>{t('thread.visibility.private')}</span>
                  </span>
                {:else}
                  <span class="gh-chip">{t('thread.visibility.shared')}</span>
                {/if}
                <strong class="gh-thread-row__title">{thread.title || thread.id}</strong>
              </div>

              <div class="gh-row">
                <span class="gh-chip {threadStatusChipClass(thread.status)}">
                  {threadStatusLabel(thread.status)}
                </span>
                {#if Number(thread.unread) > 0}
                  <span class="gh-chip gh-chip--brand">{String(thread.unread)}</span>
                {/if}
              </div>
            </div>

            <div class="gh-row gh-meta">
              {#if thread.projectId}
                <span>{thread.projectId}</span>
              {/if}
              {#if thread.branch}
                <span class="gh-mono">{thread.branch}</span>
              {/if}
              {#if thread.queuedMessages > 0}
                <span>{t('queue.position', { n: thread.queuedMessages })}</span>
              {/if}
            </div>
          </a>
        {/each}
      </div>
    {/if}
  </section>
</section>

<style>
  .gh-job-row,
  .gh-thread-row {
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s2);
    padding: var(--gh-space-s3);
    border-radius: var(--gh-radius-card);
    border: 1px solid var(--gh-color-border-default);
    background: var(--gh-color-surface-secondary);
    text-decoration: none;
    color: var(--gh-color-text-primary);
  }

  .gh-thread-row:hover {
    background: var(--gh-color-surface-hover);
    border-color: var(--gh-color-border-strong);
  }

  .gh-thread-row__title {
    color: var(--gh-color-text-primary);
    font-size: var(--gh-type-body-size);
    font-weight: var(--gh-font-weight-semibold);
  }
</style>
