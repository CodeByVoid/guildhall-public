<script lang="ts">
  // P07 Run detail — H5 read-only view (Level R) (Dev Plan §11.1, §14.1, WP-162, R6, R42, R45).
  // Shows job history/steps, route (`hub` / `node:` / `cloud:` / window), "Signed with" + V6 Windows
  // "Unsigned" / "Test-signed, internal only" labels, artifacts, side effects, and Feishu approval
  // links ONLY (zero Approve buttons). Edit/retry/cancel actions are disabled with
  // "Continue in the desktop app" / "请在桌面端继续".

  import { create } from '@bufbuild/protobuf';
  import { onMount } from 'svelte';
  import {
    BuildService,
    GetJobRequestSchema,
    JobState,
    ListQueueRequestSchema,
    type BuildJob
  } from '$lib/gen/guildhall/v1/build_pb';
  import {
    GetRunRequestSchema,
    GetRunStepsRequestSchema,
    ListSideEffectsRequestSchema,
    RunKind,
    RunService,
    type Run,
    type RunStep
  } from '$lib/gen/guildhall/v1/run_pb';
  import { SideEffectState, type SideEffect } from '$lib/gen/guildhall/v1/thread_pb';
  import { localeStore, tStore } from '$lib/l10n';
  import { parseGuildError } from '$lib/net';
  import { authStore, type AuthStore } from '$lib/state';
  import Icon from '$lib/components/Icon.svelte';
  import ReadOnlyDesktopBanner from './ReadOnlyDesktopBanner.svelte';
  import { copyOf } from './copy';
  import {
    formatBinaryBytes,
    formatCostMicro,
    formatDateTime,
    formatDurationMs,
    formatRouteLabel,
    formatSigningLabel
  } from './format';
  import './styles.css';

  export interface RunFeishuApproval {
    readonly id: string;
    readonly title: string;
    readonly category: string;
    readonly status: string;
    readonly feishuUrl: string;
  }

  export interface RunDetailData {
    readonly run: Run | null;
    readonly steps: readonly RunStep[];
    readonly jobs: readonly BuildJob[];
    readonly sideEffects: readonly SideEffect[];
    readonly approvals?: readonly RunFeishuApproval[];
  }

  export interface RunDetailApi {
    loadRunDetail: (runId: string) => Promise<RunDetailData>;
  }

  interface Props {
    runId: string;
    auth?: AuthStore;
    initialData?: RunDetailData;
    api?: RunDetailApi;
    baseHref?: string;
  }

  let { runId, auth = authStore, initialData, api, baseHref = '' }: Props = $props();

  let authState = $derived($auth);
  let locale = $derived($localeStore);
  let t = $derived($tStore);

  let run = $state<Run | null>(null);
  let steps = $state<readonly RunStep[]>([]);
  let jobs = $state<readonly BuildJob[]>([]);
  let sideEffects = $state<readonly SideEffect[]>([]);
  let approvals = $state<readonly RunFeishuApproval[]>([]);
  let loading = $state(false);
  let errorText = $state('');

  $effect(() => {
    if (!initialData) return;
    run = initialData.run;
    steps = initialData.steps;
    jobs = initialData.jobs;
    sideEffects = initialData.sideEffects;
    approvals = initialData.approvals ?? [];
  });

  async function loadDetail(): Promise<void> {
    if (initialData && !api) return;
    if (!runId) return;
    loading = true;
    errorText = '';
    try {
      if (api) {
        const loaded = await api.loadRunDetail(runId);
        run = loaded.run;
        steps = loaded.steps;
        jobs = loaded.jobs;
        sideEffects = loaded.sideEffects;
        approvals = loaded.approvals ?? [];
      } else {
        const runSvc = auth.guildClient.service(RunService);
        const buildSvc = auth.guildClient.service(BuildService);
        if (runId.startsWith('job_')) {
          const jResp = await buildSvc.getJob(create(GetJobRequestSchema, { jobId: runId }));
          run = null;
          steps = [];
          jobs = jResp.job ? [jResp.job] : [];
          sideEffects = [];
          approvals = [];
        } else {
          const [rResp, stResp, seResp, qResp] = await Promise.all([
            runSvc.getRun(create(GetRunRequestSchema, { runId })),
            runSvc.getRunSteps(create(GetRunStepsRequestSchema, { runId })),
            runSvc.listSideEffects(create(ListSideEffectsRequestSchema, { runId })),
            buildSvc.listQueue(create(ListQueueRequestSchema, { includeRecent: true }))
          ]);
          run = rResp.run ?? null;
          steps = stResp.steps;
          sideEffects = seResp.sideEffects;
          const thId = run?.threadId ?? '';
          const turnId = run?.turn?.id ?? run?.refId ?? '';
          jobs = qResp.jobs.filter(
            (j) =>
              j.id === runId ||
              (turnId !== '' && j.turnId === turnId) ||
              (thId !== '' && j.threadId === thId)
          );
          approvals = [];
        }
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      loading = false;
    }
  }

  onMount(() => {
    if (!initialData) {
      void loadDetail();
    }
  });

  let primaryJob = $derived(jobs[0] ?? null);
  let allArtifacts = $derived.by(() =>
    jobs.flatMap((j) =>
      j.artifacts.map((art) => ({
        jobId: j.id,
        artifact: art,
        signedWith: j.signedWith
      }))
    )
  );

  function kindLabel(k: RunKind): string {
    if (k === RunKind.AUTOMATION) return copyOf(locale, 'runsKindAutomation');
    if (k === RunKind.REPORT) return copyOf(locale, 'runsKindReport');
    return copyOf(locale, 'runsKindTurn');
  }

  function jobStateLabel(st: JobState): string {
    switch (st) {
      case JobState.QUEUED:
        return t('build.workspace.waiting');
      case JobState.HELD:
        return copyOf(locale, 'runsStateHeld');
      case JobState.PREPARING:
      case JobState.RUNNING:
        return copyOf(locale, 'runsStateRunning');
      case JobState.SUCCEEDED:
        return copyOf(locale, 'runsStateDone');
      case JobState.INTERRUPTED:
        return copyOf(locale, 'runsStateInterrupted');
      default:
        return copyOf(locale, 'runsStateFailed');
    }
  }

  function jobStateChip(st: JobState): string {
    if (st === JobState.SUCCEEDED) return 'gh-chip--success';
    if (st === JobState.RUNNING || st === JobState.PREPARING) return 'gh-chip--brand';
    if (st === JobState.QUEUED || st === JobState.HELD) return 'gh-chip--warning';
    return 'gh-chip--critical';
  }

  function sideEffectStateLabel(st: SideEffectState): string {
    switch (st) {
      case SideEffectState.CONFIRMED:
        return 'confirmed';
      case SideEffectState.UNCERTAIN:
        return 'uncertain';
      case SideEffectState.FAILED:
        return 'failed';
      case SideEffectState.DISCARDED:
        return 'discarded';
      case SideEffectState.EXECUTING:
        return 'executing';
      default:
        return 'planned';
    }
  }

  let clock24h = $derived(authState.me?.clock24h ?? true);
</script>

<section class="gh-page" aria-labelledby="p07-title" data-testid="page-p07-run-detail">
  <header class="gh-page-header">
    <div class="gh-page-title-group">
      <Icon name="runs" size="lg" />
      <div>
        <h1 id="p07-title" class="gh-page-title">{t('page.p07.title')}</h1>
        <p class="gh-page-subtitle">
          <span class="gh-mono">{run?.id || primaryJob?.id || runId}</span>
          · {copyOf(locale, 'runDetailSubtitle')}
        </p>
      </div>
    </div>

    <div class="gh-row">
      {#if run?.threadId || primaryJob?.threadId}
        <a
          class="gh-btn gh-btn--sm"
          href={`${baseHref}/threads/${run?.threadId || primaryJob?.threadId}`}
        >
          {copyOf(locale, 'openThread')}
        </a>
      {/if}
      <button
        type="button"
        class="gh-btn gh-btn--sm"
        disabled
        title={copyOf(locale, 'continueInDesktopApp')}
        data-testid="p07-retry-disabled"
      >
        {copyOf(locale, 'runRetryDisabled')}
      </button>
      <button
        type="button"
        class="gh-btn gh-btn--sm"
        disabled
        title={copyOf(locale, 'continueInDesktopApp')}
        data-testid="p07-cancel-disabled"
      >
        {copyOf(locale, 'runCancelDisabled')}
      </button>
    </div>
  </header>

  <ReadOnlyDesktopBanner desktopUrl={`guildhall://run/${encodeURIComponent(runId)}`} />

  {#if errorText}
    <div class="gh-card gh-card--critical" role="alert">
      <div class="gh-row gh-row--between">
        <span>{errorText}</span>
        <button type="button" class="gh-btn gh-btn--sm" onclick={loadDetail}>
          {t('common.retry')}
        </button>
      </div>
    </div>
  {/if}

  {#if loading && !run && jobs.length === 0}
    <div class="gh-empty">{t('common.loading')}</div>
  {:else if !run && jobs.length === 0}
    <div class="gh-empty">{copyOf(locale, 'noData')}</div>
  {:else}
    <!-- Run Overview -->
    {#if run}
      <section class="gh-card" aria-labelledby="p07-overview-heading">
        <div class="gh-row gh-row--between">
          <h2 id="p07-overview-heading" class="gh-section-heading">
            {run.summary || run.id}
          </h2>
          <div class="gh-row">
            <span class="gh-chip">{kindLabel(run.kind)}</span>
            <span class="gh-chip gh-chip--brand">{run.state || '—'}</span>
          </div>
        </div>

        <div class="gh-row gh-meta">
          <span>{copyOf(locale, 'initiatorLabel')}: {run.initiatorId || '—'}</span>
          {#if run.projectId}
            <span>{run.projectId}</span>
          {/if}
          <span>
            {t('run.detail.duration')}:
            {formatDurationMs(
              run.startedAt ? Number(run.startedAt) : null,
              run.endedAt ? Number(run.endedAt) : null
            )}
          </span>
          <span>{copyOf(locale, 'runCostLabel')}: {formatCostMicro(run.costMicro)}</span>
          {#if run.turn}
            <span>
              {copyOf(locale, 'runModelLabel')}: {run.turn.backend}
              {run.turn.model ? ` / ${run.turn.model}` : ''}
            </span>
            <span>
              {copyOf(locale, 'runTokensLabel')}: {Number(run.turn.tokensIn)} in / {Number(
                run.turn.tokensOut
              )} out
            </span>
          {/if}
        </div>
      </section>
    {/if}

    <!-- Job History with Route & Signed With (V6 R42/R45) -->
    <section class="gh-card" aria-labelledby="p07-jobs-heading">
      <h2 id="p07-jobs-heading" class="gh-section-heading">{copyOf(locale, 'runStepsTitle')}</h2>

      {#if jobs.length > 0}
        <div class="gh-stack">
          {#each jobs as job (job.id)}
            {@const routeText = formatRouteLabel(job.route, locale)}
            {@const signedText = formatSigningLabel(job.signedWith, locale)}
            <article class="gh-card gh-card--tinted" data-testid="p07-job-row">
              <div class="gh-row gh-row--between">
                <div class="gh-row">
                  <strong>{job.title || job.id}</strong>
                  <span class="gh-chip {jobStateChip(job.state)}">{jobStateLabel(job.state)}</span>
                  <span class="gh-chip" data-testid="p07-route-badge">
                    {copyOf(locale, 'routeLabel')}: {routeText}
                  </span>
                </div>
                <a class="gh-btn gh-btn--sm" href={`${baseHref}/builds/${job.id}`}>
                  {t('page.p08.title')}
                </a>
              </div>

              <div class="gh-row gh-meta">
                <span class="gh-mono">{job.id}</span>
                {#if job.buildNumber !== undefined}
                  <span>{copyOf(locale, 'runBuildNumberLabel')}: {Number(job.buildNumber)}</span>
                {/if}
                {#if job.srcCommit}
                  <span class="gh-mono">{copyOf(locale, 'runCommitLabel')}: {job.srcCommit.slice(0, 8)}</span>
                {/if}
                {#if job.exitCode !== undefined}
                  <span>{copyOf(locale, 'runExitCodeLabel')}: {job.exitCode}</span>
                {/if}
                <span>
                  {t('run.detail.duration')}:
                  {formatDurationMs(
                    job.startedAt ? Number(job.startedAt) : Number(job.enqueuedAt),
                    job.endedAt ? Number(job.endedAt) : null
                  )}
                </span>
              </div>

              {#if signedText}
                <div class="gh-row" data-testid="p07-signed-with">
                  <Icon name="signing" size="sm" />
                  <span class="gh-meta">{copyOf(locale, 'signedWithLabel')}:</span>
                  <span class="gh-chip gh-chip--info" data-testid="p07-signing-label">{signedText}</span>
                </div>
              {/if}

              {#if job.summary}
                <p class="gh-meta p07-summary">{job.summary}</p>
              {/if}
            </article>
          {/each}
        </div>
      {/if}

      {#if steps.length > 0}
        <ol class="p07-steps">
          {#each steps as step (step.index)}
            <li class="p07-step" data-testid="p07-step-row">
              <div class="gh-row gh-row--between">
                <div class="gh-row">
                  <span class="gh-mono">#{step.index}</span>
                  <strong>{step.title}</strong>
                  <span class="gh-chip">{step.kind}</span>
                </div>
                <span class="gh-chip">{step.state}</span>
              </div>
              {#if step.detail}
                <p class="gh-meta p07-summary">{step.detail}</p>
              {/if}
            </li>
          {/each}
        </ol>
      {:else if jobs.length === 0}
        <p class="gh-meta">{copyOf(locale, 'runStepsEmpty')}</p>
      {/if}
    </section>

    <!-- Artifacts -->
    <section class="gh-card" aria-labelledby="p07-artifacts-heading">
      <h2 id="p07-artifacts-heading" class="gh-section-heading">
        {copyOf(locale, 'runArtifactsTitle')}
      </h2>
      {#if allArtifacts.length === 0}
        <p class="gh-meta">{copyOf(locale, 'runArtifactsEmpty')}</p>
      {:else}
        <div class="gh-stack">
          {#each allArtifacts as entry (`${entry.jobId}-${entry.artifact.name}`)}
            {@const winLabel = formatSigningLabel(entry.signedWith, locale)}
            <div class="gh-row gh-row--between p07-artifact-row" data-testid="p07-artifact-row">
              <div class="gh-row">
                <strong class="gh-mono">{entry.artifact.name}</strong>
                <span class="gh-chip">{formatBinaryBytes(entry.artifact.sizeBytes)}</span>
                {#if entry.artifact.retentionClass}
                  <span class="gh-chip">{entry.artifact.retentionClass}</span>
                {/if}
                {#if winLabel}
                  <span class="gh-chip gh-chip--info">{winLabel}</span>
                {/if}
              </div>
              <span class="gh-mono gh-meta">{entry.artifact.sha256.slice(0, 12)}</span>
            </div>
          {/each}
        </div>
      {/if}
    </section>

    <!-- Feishu Approvals (Link Only — ZERO Approve buttons per CR10/R6) -->
    <section class="gh-card" aria-labelledby="p07-approvals-heading">
      <h2 id="p07-approvals-heading" class="gh-section-heading">
        {copyOf(locale, 'runApprovalsTitle')}
      </h2>
      <p class="gh-meta p07-summary">{copyOf(locale, 'redLinePolicyHint')}</p>
      {#if approvals.length === 0}
        <p class="gh-meta p07-summary">{copyOf(locale, 'runApprovalsEmpty')}</p>
      {:else}
        <div class="gh-stack">
          {#each approvals as ap (ap.id)}
            <div class="gh-row gh-row--between p07-artifact-row" data-testid="p07-approval-row">
              <div class="gh-row">
                <strong>{ap.title}</strong>
                <span class="gh-chip gh-chip--warning">{ap.status}</span>
                {#if ap.category}
                  <span class="gh-chip">{ap.category}</span>
                {/if}
              </div>
              {#if ap.feishuUrl}
                <a
                  class="gh-btn gh-btn--sm"
                  href={ap.feishuUrl}
                  target="_blank"
                  rel="noopener noreferrer"
                  data-testid="p07-feishu-approval-link"
                >
                  {copyOf(locale, 'openInFeishu')}
                </a>
              {/if}
            </div>
          {/each}
        </div>
      {/if}
    </section>

    <!-- Side Effects -->
    {#if sideEffects.length > 0}
      <section class="gh-card" aria-labelledby="p07-effects-heading">
        <h2 id="p07-effects-heading" class="gh-section-heading">
          {copyOf(locale, 'runSideEffectsTitle')}
        </h2>
        <div class="gh-stack">
          {#each sideEffects as se (se.id)}
            <div class="gh-row gh-row--between p07-artifact-row">
              <div class="gh-row">
                <strong>{se.kind}</strong>
                <span class="gh-meta">{se.target}</span>
              </div>
              <div class="gh-row">
                <span class="gh-chip">{sideEffectStateLabel(se.state)}</span>
                <span class="gh-meta">{formatDateTime(se.updatedAt, locale, clock24h)}</span>
              </div>
            </div>
          {/each}
        </div>
      </section>
    {/if}
  {/if}
</section>

<style>
  .p07-summary {
    margin: 0;
  }

  .p07-steps {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s2);
  }

  .p07-step,
  .p07-artifact-row {
    padding: var(--gh-space-s3);
    border-radius: var(--gh-radius-card);
    border: 1px solid var(--gh-color-border-subtle);
    background: var(--gh-color-surface-secondary);
  }
</style>
