<script lang="ts">
  // P08 Build workspace — H5 read-only view (Level R) (Dev Plan §11.1, §14.1, WP-162, R13, R14, R42, R45, R48).
  // Shows read-only build queue list (positions, ETA, dynamic `{start}` / `{end}` / `{countdown}` window wait,
  // NEVER hardcoded 01:00/05:00), diff summary & log viewer, with "Continue in the desktop app" / "请在桌面端继续"
  // for terminal takeover and queue mutations.

  import { create } from '@bufbuild/protobuf';
  import { onMount } from 'svelte';
  import {
    BuildService,
    GetJobLogRequestSchema,
    GetJobRequestSchema,
    JobState,
    ListQueueRequestSchema,
    ResourceClass,
    RouteKind,
    type BuildJob,
    type QueueStatus
  } from '$lib/gen/guildhall/v1/build_pb';
  import { formatClockTime, localeStore, tStore } from '$lib/l10n';
  import { parseGuildError } from '$lib/net';
  import { authStore, hubStatusStore, type AuthStore, type HubStatusStore } from '$lib/state';
  import Icon from '$lib/components/Icon.svelte';
  import ReadOnlyDesktopBanner from './ReadOnlyDesktopBanner.svelte';
  import { copyOf } from './copy';
  import {
    formatBinaryBytes,
    formatDateTime,
    formatDurationMs,
    formatQueuePositionEta,
    formatRemainingCountdown,
    formatRouteLabel,
    formatSigningLabel
  } from './format';
  import './styles.css';

  export interface BuildDiffEntry {
    readonly path: string;
    readonly added: number;
    readonly removed: number;
  }

  export interface BuildWorkspaceData {
    readonly jobs: readonly BuildJob[];
    readonly queueStatus: QueueStatus | null;
    readonly selectedJobId?: string;
    readonly logText?: string;
    readonly logTotalBytes?: number;
    readonly diffSummary?: readonly BuildDiffEntry[];
  }

  export interface BuildWorkspaceApi {
    listQueue: () => Promise<{ jobs: readonly BuildJob[]; status: QueueStatus | null }>;
    getJob?: (jobId: string) => Promise<BuildJob | null>;
    getJobLog?: (jobId: string, offset: number, length: number) => Promise<{ text: string; totalBytes: number; complete: boolean }>;
  }

  interface Props {
    initialJobId?: string;
    auth?: AuthStore;
    hubStatus?: HubStatusStore;
    initialData?: BuildWorkspaceData;
    api?: BuildWorkspaceApi;
    baseHref?: string;
  }

  let {
    initialJobId = '',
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

  let jobs = $state<readonly BuildJob[]>([]);
  let queueStatus = $state<QueueStatus | null>(null);
  let selectedJobId = $state('');
  let logText = $state('');
  let logTotalBytes = $state(0);
  let logLoading = $state(false);
  let diffSummary = $state<readonly BuildDiffEntry[]>([]);
  let loading = $state(false);
  let errorText = $state('');

  const decoder = new TextDecoder('utf-8', { fatal: false });

  $effect(() => {
    if (!initialData) return;
    jobs = initialData.jobs;
    queueStatus = initialData.queueStatus;
    selectedJobId = initialJobId || initialData.selectedJobId || initialData.jobs[0]?.id || '';
    logText = initialData.logText ?? '';
    logTotalBytes = initialData.logTotalBytes ?? (initialData.logText?.length ?? 0);
    diffSummary = initialData.diffSummary ?? [];
  });

  $effect(() => {
    if (initialJobId && initialJobId !== selectedJobId) {
      selectedJobId = initialJobId;
      if (!initialData || api?.getJobLog) {
        void loadJobLog(initialJobId);
      }
    }
  });

  let selectedJob = $derived(jobs.find((j) => j.id === selectedJobId) ?? jobs[0] ?? null);
  let clock24h = $derived(authState.me?.clock24h ?? true);

  let windowStart = $derived(hubSnap.status?.window?.start || '');
  let windowEnd = $derived(hubSnap.status?.window?.end || '');
  let windowCountdown = $derived.by(() => {
    const win = hubSnap.status?.window;
    if (!win) return '';
    const serverNow = Date.now() + hubSnap.serverTimeOffsetMs;
    const targetMs = win.active ? win.next_end_at : win.next_start_at;
    if (!targetMs) return '';
    return formatRemainingCountdown(Math.max(0, targetMs - serverNow), locale);
  });

  async function loadQueue(): Promise<void> {
    if (initialData && !api) return;
    loading = true;
    errorText = '';
    try {
      if (api) {
        const res = await api.listQueue();
        jobs = res.jobs;
        queueStatus = res.status;
      } else {
        const buildSvc = auth.guildClient.service(BuildService);
        const res = await buildSvc.listQueue(create(ListQueueRequestSchema, { includeRecent: true }));
        jobs = res.jobs;
        queueStatus = res.status ?? null;
        if (initialJobId && !jobs.some((j) => j.id === initialJobId)) {
          try {
            const single = await buildSvc.getJob(create(GetJobRequestSchema, { jobId: initialJobId }));
            if (single.job) {
              jobs = [single.job, ...jobs];
            }
          } catch {
            // Keep queue listing even if single lookup fails.
          }
        }
      }
      const nextId = initialJobId || selectedJobId || jobs[0]?.id || '';
      selectedJobId = nextId;
      if (nextId) {
        await loadJobLog(nextId);
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      loading = false;
    }
  }

  async function loadJobLog(jobId: string): Promise<void> {
    if (!jobId) return;
    if (initialData && !api?.getJobLog) return;
    logLoading = true;
    try {
      if (api?.getJobLog) {
        const res = await api.getJobLog(jobId, 0, 65536);
        logText = res.text;
        logTotalBytes = res.totalBytes;
      } else {
        const buildSvc = auth.guildClient.service(BuildService);
        const res = await buildSvc.getJobLog(
          create(GetJobLogRequestSchema, { jobId, offset: 0n, length: 65536n })
        );
        logText = decoder.decode(res.data);
        logTotalBytes = Number(res.totalBytes);
      }
    } catch {
      // Log may not exist yet for queued jobs.
      logText = '';
      logTotalBytes = 0;
    } finally {
      logLoading = false;
    }
  }

  function selectJob(jobId: string): void {
    selectedJobId = jobId;
    if (!initialData || api?.getJobLog) {
      void loadJobLog(jobId);
    }
  }

  onMount(() => {
    if (!initialData) {
      void loadQueue();
    }
  });

  function waitTextFor(job: BuildJob): string {
    if (job.state !== JobState.QUEUED) return '';
    if (job.waitingReason === 'heavy_window' || job.route?.kind === RouteKind.WINDOW) {
      if (windowStart) {
        return t('job.wait.heavyWindow', { start: windowStart });
      }
      return t('job.wait.noWindow');
    }
    if (job.waitingReason === 'memory_hold') {
      return t('job.wait.memoryHold');
    }
    if (job.waitingReason === 'node' && job.nodeName) {
      return t('job.wait.node', { name: job.nodeName });
    }
    return formatQueuePositionEta(
      job.position || 1,
      job.etaAt ? Number(job.etaAt) : null,
      locale,
      clock24h
    );
  }

  function resourceClassLabel(rc: ResourceClass): string {
    if (rc === ResourceClass.HEAVY) return 'heavy';
    if (rc === ResourceClass.LIGHT) return 'light';
    return 'standard';
  }

  function stateChipClass(st: JobState): string {
    if (st === JobState.SUCCEEDED) return 'gh-chip--success';
    if (st === JobState.RUNNING || st === JobState.PREPARING) return 'gh-chip--brand';
    if (st === JobState.QUEUED || st === JobState.HELD) return 'gh-chip--warning';
    return 'gh-chip--critical';
  }

  function stateLabel(st: JobState): string {
    switch (st) {
      case JobState.QUEUED:
        return t('build.workspace.waiting');
      case JobState.HELD:
        return copyOf(locale, 'runsStateHeld');
      case JobState.PREPARING:
      case JobState.RUNNING:
        return t('build.workspace.running');
      case JobState.SUCCEEDED:
        return copyOf(locale, 'runsStateDone');
      case JobState.INTERRUPTED:
        return copyOf(locale, 'runsStateInterrupted');
      default:
        return copyOf(locale, 'runsStateFailed');
    }
  }
</script>

<section class="gh-page gh-page--wide" aria-labelledby="p08-title" data-testid="page-p08-builds">
  <header class="gh-page-header">
    <div class="gh-page-title-group">
      <Icon name="build-queue" size="lg" />
      <div>
        <h1 id="p08-title" class="gh-page-title">{t('page.p08.title')}</h1>
        <p class="gh-page-subtitle">{copyOf(locale, 'buildWorkspaceSubtitle')}</p>
      </div>
    </div>

    <div class="gh-row">
      <button type="button" class="gh-btn gh-btn--sm" onclick={loadQueue}>
        {t('common.refresh')}
      </button>
      <button
        type="button"
        class="gh-btn gh-btn--sm"
        disabled
        title={copyOf(locale, 'continueInDesktopApp')}
        data-testid="p08-terminal-takeover-disabled"
      >
        <Icon name="terminal" size="sm" />
        <span>{t('build.workspace.terminalTakeover')}</span>
      </button>
    </div>
  </header>

  <ReadOnlyDesktopBanner
    hint={`${copyOf(locale, 'buildTerminalHint')} ${copyOf(locale, 'desktopOnlyHint')}`}
    desktopUrl={selectedJob
      ? `guildhall://job/${encodeURIComponent(selectedJob.id)}`
      : 'guildhall://builds'}
  />

  {#if queueStatus?.paused}
    <div class="gh-card gh-card--warning" role="status" data-testid="p08-paused-banner">
      <div class="gh-row">
        <Icon name="alert-warning" size="sm" />
        <strong>{copyOf(locale, 'buildPausedBanner')}</strong>
        {#if queueStatus.pausedBy}
          <span class="gh-meta">
            {queueStatus.pausedBy}
            {#if queueStatus.pausedAt}
              · {formatClockTime(Number(queueStatus.pausedAt), locale, clock24h)}
            {/if}
          </span>
        {/if}
      </div>
    </div>
  {/if}

  {#if queueStatus?.manualWindow}
    <div class="gh-card gh-card--info" role="status" data-testid="p08-manual-window">
      <div class="gh-row">
        <Icon name="exclusive-window" size="sm" />
        <span>
          {t('hub.status.window.manual', {
            name: queueStatus.manualWindow.byName || queueStatus.manualWindow.by,
            time: formatClockTime(Number(queueStatus.manualWindow.at), locale, clock24h),
            end: windowEnd || '—'
          })}
        </span>
      </div>
    </div>
  {:else if hubSnap.status?.window?.active && windowEnd}
    <div class="gh-card gh-card--warning" role="status" data-testid="p08-window-banner">
      <div class="gh-row">
        <Icon name="exclusive-window" size="sm" />
        <span>{t('hub.status.window.body', { end: windowEnd })}</span>
        {#if windowCountdown}
          <span class="gh-chip">{t('hub.status.window.countdown', { countdown: windowCountdown })}</span>
        {/if}
      </div>
    </div>
  {/if}

  {#if errorText}
    <div class="gh-card gh-card--critical" role="alert">{errorText}</div>
  {/if}

  <div class="p08-layout">
    <!-- Read-only Queue List -->
    <section class="gh-card" aria-labelledby="p08-queue-heading">
      <div class="gh-row gh-row--between">
        <h2 id="p08-queue-heading" class="gh-section-heading">
          {copyOf(locale, 'buildQueueTitle')} ({jobs.length})
        </h2>
      </div>

      {#if loading && jobs.length === 0}
        <div class="gh-empty">{t('common.loading')}</div>
      {:else if jobs.length === 0}
        <div class="gh-empty">{t('admin.queue.empty')}</div>
      {:else}
        <div class="gh-stack">
          {#each jobs as job (job.id)}
            {@const isSelected = selectedJob?.id === job.id}
            {@const waitText = waitTextFor(job)}
            {@const signedText = formatSigningLabel(job.signedWith, locale)}
            <button
              type="button"
              class="p08-job-btn"
              class:p08-job-btn--selected={isSelected}
              onclick={() => selectJob(job.id)}
              data-testid="p08-queue-row"
            >
              <div class="gh-row gh-row--between">
                <strong>{job.title || job.id}</strong>
                <span class="gh-chip {stateChipClass(job.state)}">{stateLabel(job.state)}</span>
              </div>

              <div class="gh-row gh-meta">
                <span class="gh-chip">{resourceClassLabel(job.resourceClass)}</span>
                <span class="gh-chip" data-testid="p08-route-badge">
                  {copyOf(locale, 'routeLabel')}: {formatRouteLabel(job.route, locale)}
                </span>
                {#if job.position > 0 && job.state === JobState.QUEUED}
                  <span data-testid="p08-job-eta">
                    {formatQueuePositionEta(
                      job.position,
                      job.etaAt ? Number(job.etaAt) : null,
                      locale,
                      clock24h
                    )}
                  </span>
                {/if}
              </div>

              {#if waitText && (job.waitingReason === 'heavy_window' || job.route?.kind === RouteKind.WINDOW)}
                <p class="gh-meta p08-wait-line" data-testid="p08-window-wait">{waitText}</p>
              {/if}

              {#if signedText}
                <div class="gh-row">
                  <span class="gh-chip gh-chip--info">{signedText}</span>
                </div>
              {/if}
            </button>
          {/each}
        </div>
      {/if}
    </section>

    <!-- Selected Job Detail: Diff Summary + Log Viewer -->
    <section class="gh-stack">
      {#if !selectedJob}
        <div class="gh-empty">{copyOf(locale, 'buildSelectJobPrompt')}</div>
      {:else}
        <article class="gh-card" data-testid="p08-selected-job">
          <div class="gh-row gh-row--between">
            <h2 class="gh-section-heading">{selectedJob.title || selectedJob.id}</h2>
            <div class="gh-row">
              <a class="gh-btn gh-btn--sm" href={`${baseHref}/runs/${selectedJob.id}`}>
                {t('page.p07.title')}
              </a>
              {#if selectedJob.threadId}
                <a class="gh-btn gh-btn--sm" href={`${baseHref}/threads/${selectedJob.threadId}`}>
                  {copyOf(locale, 'openThread')}
                </a>
              {/if}
              <button
                type="button"
                class="gh-btn gh-btn--sm"
                disabled
                title={copyOf(locale, 'continueInDesktopApp')}
              >
                {t('build.workspace.cancelJob')}
              </button>
            </div>
          </div>

          <div class="gh-row gh-meta">
            <span class="gh-mono">{selectedJob.id}</span>
            <span>{copyOf(locale, 'routeLabel')}: {formatRouteLabel(selectedJob.route, locale)}</span>
            {#if selectedJob.srcCommit}
              <span class="gh-mono">{selectedJob.srcCommit.slice(0, 8)}</span>
            {/if}
            {#if selectedJob.cwdRel}
              <span class="gh-mono">{selectedJob.cwdRel}</span>
            {/if}
            <span>
              {t('run.detail.duration')}:
              {formatDurationMs(
                selectedJob.startedAt ? Number(selectedJob.startedAt) : Number(selectedJob.enqueuedAt),
                selectedJob.endedAt ? Number(selectedJob.endedAt) : null
              )}
            </span>
            <span>{formatDateTime(selectedJob.enqueuedAt, locale, clock24h)}</span>
          </div>

          {#if selectedJob.cmd}
            <pre class="p08-cmd gh-mono">{selectedJob.cmd}</pre>
          {/if}
        </article>

        <!-- Diff summary -->
        <article class="gh-card" aria-labelledby="p08-diff-heading">
          <h3 id="p08-diff-heading" class="gh-section-heading">
            {copyOf(locale, 'buildDiffSummaryTitle')}
          </h3>
          {#if diffSummary.length === 0}
            <p class="gh-meta p08-wait-line">{copyOf(locale, 'buildDiffSummaryEmpty')}</p>
          {:else}
            <div class="gh-stack">
              {#each diffSummary as d (d.path)}
                <div class="gh-row gh-row--between p08-diff-row" data-testid="p08-diff-row">
                  <span class="gh-mono">{d.path}</span>
                  <div class="gh-row">
                    <span class="gh-chip gh-chip--success">+{d.added}</span>
                    <span class="gh-chip gh-chip--critical">-{d.removed}</span>
                  </div>
                </div>
              {/each}
            </div>
          {/if}
        </article>

        <!-- Read-only Log Viewer -->
        <article class="gh-card" aria-labelledby="p08-log-heading">
          <div class="gh-row gh-row--between">
            <h3 id="p08-log-heading" class="gh-section-heading">
              {copyOf(locale, 'buildLogViewerTitle')}
            </h3>
            {#if logTotalBytes > 0}
              <span class="gh-meta">{formatBinaryBytes(logTotalBytes)}</span>
            {/if}
          </div>

          {#if logLoading}
            <div class="gh-empty">{t('common.loading')}</div>
          {:else if !logText}
            <div class="gh-empty">{copyOf(locale, 'buildLogEmpty')}</div>
          {:else}
            <pre class="p08-log gh-mono" data-testid="p08-log-viewer">{logText}</pre>
          {/if}
        </article>
      {/if}
    </section>
  </div>
</section>

<style>
  .p08-layout {
    display: grid;
    grid-template-columns: 1fr;
    gap: var(--gh-space-s4);
  }

  @media (min-width: 900px) {
    .p08-layout {
      grid-template-columns: minmax(280px, 360px) minmax(0, 1fr);
      align-items: start;
    }
  }

  .p08-job-btn {
    width: 100%;
    text-align: left;
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s2);
    padding: var(--gh-space-s3);
    border-radius: var(--gh-radius-card);
    border: 1px solid var(--gh-color-border-default);
    background: var(--gh-color-surface-secondary);
    color: var(--gh-color-text-primary);
    font-family: var(--gh-font-sans);
    cursor: pointer;
  }

  .p08-job-btn--selected {
    border-color: var(--gh-color-brand-primary);
    background: var(--gh-color-brand-primary-tint);
  }

  .p08-wait-line {
    margin: 0;
  }

  .p08-cmd {
    margin: 0;
    padding: var(--gh-space-s2) var(--gh-space-s3);
    border-radius: var(--gh-radius-input);
    background: var(--gh-color-surface-secondary);
    border: 1px solid var(--gh-color-border-subtle);
    overflow-x: auto;
  }

  .p08-diff-row {
    padding: var(--gh-space-s2) var(--gh-space-s3);
    border-radius: var(--gh-radius-input);
    background: var(--gh-color-surface-secondary);
  }

  .p08-log {
    margin: 0;
    max-height: 360px;
    overflow: auto;
    padding: var(--gh-space-s3);
    border-radius: var(--gh-radius-card);
    background: var(--gh-color-terminal-background);
    color: var(--gh-color-terminal-text);
    white-space: pre-wrap;
    word-break: break-word;
  }
</style>
