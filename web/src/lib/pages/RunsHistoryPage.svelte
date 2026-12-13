<script lang="ts">
  // P12 Runs history (Dev Plan §11.1, §14.1, R42, R45).
  // Filterable history of agent runs & build jobs (project, kind, state, initiator, route,
  // "Signed with" summary including V6 "Unsigned" / "Test-signed, internal only" Windows labels).

  import { create } from '@bufbuild/protobuf';
  import { onMount } from 'svelte';
  import {
    BuildService,
    JobState,
    ListQueueRequestSchema,
    type BuildJob
  } from '$lib/gen/guildhall/v1/build_pb';
  import {
    RunKind,
    RunService,
    RunServiceListRunsRequestSchema,
    type Run
  } from '$lib/gen/guildhall/v1/run_pb';
  import { localeStore, tStore } from '$lib/l10n';
  import { parseGuildError } from '$lib/net';
  import { authStore, type AuthStore } from '$lib/state';
  import Icon from '$lib/components/Icon.svelte';
  import { copyOf } from './copy';
  import {
    formatCostMicro,
    formatDateTime,
    formatDurationMs,
    formatRouteLabel,
    formatSigningLabel
  } from './format';
  import './styles.css';

  export interface RunsHistoryData {
    readonly runs: readonly Run[];
    readonly jobs: readonly BuildJob[];
  }

  export interface RunsHistoryApi {
    listRuns: () => Promise<readonly Run[]>;
    listJobs: () => Promise<readonly BuildJob[]>;
  }

  interface Props {
    auth?: AuthStore;
    initialData?: RunsHistoryData;
    api?: RunsHistoryApi;
    baseHref?: string;
  }

  let { auth = authStore, initialData, api, baseHref = '' }: Props = $props();

  let authState = $derived($auth);
  let locale = $derived($localeStore);
  let t = $derived($tStore);

  let runs = $state<readonly Run[]>([]);
  let jobs = $state<readonly BuildJob[]>([]);
  let projectFilter = $state('all');
  let kindFilter = $state('all');
  let stateFilter = $state('all');
  let initiatorQuery = $state('');
  let loading = $state(false);
  let errorText = $state('');

  $effect(() => {
    if (!initialData) return;
    runs = initialData.runs;
    jobs = initialData.jobs;
  });

  async function loadRuns(): Promise<void> {
    if (initialData && !api) return;
    loading = true;
    errorText = '';
    try {
      if (api) {
        const [rList, jList] = await Promise.all([api.listRuns(), api.listJobs()]);
        runs = rList;
        jobs = jList;
      } else {
        const runSvc = auth.guildClient.service(RunService);
        const buildSvc = auth.guildClient.service(BuildService);
        const [rResp, jResp] = await Promise.all([
          runSvc.listRuns(create(RunServiceListRunsRequestSchema, { pageSize: 100 })),
          buildSvc.listQueue(create(ListQueueRequestSchema, { includeRecent: true }))
        ]);
        runs = rResp.runs;
        jobs = jResp.jobs;
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      loading = false;
    }
  }

  onMount(() => {
    if (!initialData) {
      void loadRuns();
    }
  });

  interface UnifiedRunItem {
    readonly id: string;
    readonly source: 'run' | 'build';
    readonly kindKey: 'turn' | 'automation' | 'report' | 'build';
    readonly projectId: string;
    readonly threadId: string;
    readonly title: string;
    readonly state: string;
    readonly stateGroup: 'running' | 'done' | 'failed' | 'held' | 'interrupted';
    readonly initiator: string;
    readonly routeLabel: string;
    readonly signedWithLabel: string;
    readonly startedAt: number;
    readonly endedAt: number | null;
    readonly costLabel: string;
  }

  function mapRunKind(k: RunKind): 'turn' | 'automation' | 'report' {
    if (k === RunKind.AUTOMATION) return 'automation';
    if (k === RunKind.REPORT) return 'report';
    return 'turn';
  }

  function normalizeStateGroup(st: string): 'running' | 'done' | 'failed' | 'held' | 'interrupted' {
    const low = st.toLowerCase();
    if (low.includes('held')) return 'held';
    if (low.includes('interrupt')) return 'interrupted';
    if (low.includes('fail') || low.includes('cancel') || low.includes('time') || low.includes('stop')) {
      return 'failed';
    }
    if (low.includes('run') || low.includes('pend') || low.includes('queue') || low.includes('prep') || low.includes('start')) {
      return 'running';
    }
    return 'done';
  }

  let unifiedItems = $derived.by((): readonly UnifiedRunItem[] => {
    const out: UnifiedRunItem[] = [];
    for (const r of runs) {
      out.push({
        id: r.id,
        source: 'run',
        kindKey: mapRunKind(r.kind),
        projectId: r.projectId,
        threadId: r.threadId,
        title: r.summary || r.refId || r.id,
        state: r.state || 'completed',
        stateGroup: normalizeStateGroup(r.state || 'completed'),
        initiator: r.initiatorId,
        routeLabel: r.turn?.backend || t('job.route.hub'),
        signedWithLabel: '',
        startedAt: Number(r.startedAt ?? 0n),
        endedAt: r.endedAt !== undefined ? Number(r.endedAt) : null,
        costLabel: formatCostMicro(r.costMicro)
      });
    }
    for (const j of jobs) {
      const stateName = JobState[j.state] || 'QUEUED';
      out.push({
        id: j.id,
        source: 'build',
        kindKey: 'build',
        projectId: j.projectId,
        threadId: j.threadId,
        title: j.title || j.summary || j.id,
        state: stateName,
        stateGroup: normalizeStateGroup(stateName),
        initiator: j.initiatorId,
        routeLabel: formatRouteLabel(j.route, locale),
        signedWithLabel: formatSigningLabel(j.signedWith, locale),
        startedAt: Number(j.startedAt ?? j.enqueuedAt),
        endedAt: j.endedAt !== undefined ? Number(j.endedAt) : null,
        costLabel: ''
      });
    }
    out.sort((a, b) => b.startedAt - a.startedAt);
    return out;
  });

  let projectOptions = $derived(
    Array.from(new Set(unifiedItems.map((it) => it.projectId).filter(Boolean))).sort()
  );

  let filteredItems = $derived.by(() => {
    const q = initiatorQuery.trim().toLowerCase();
    return unifiedItems.filter((it) => {
      if (projectFilter !== 'all' && it.projectId !== projectFilter) return false;
      if (kindFilter !== 'all' && it.kindKey !== kindFilter) return false;
      if (stateFilter !== 'all' && it.stateGroup !== stateFilter) return false;
      if (q && !it.initiator.toLowerCase().includes(q) && !it.title.toLowerCase().includes(q)) {
        return false;
      }
      return true;
    });
  });

  function kindLabel(k: UnifiedRunItem['kindKey']): string {
    if (k === 'turn') return copyOf(locale, 'runsKindTurn');
    if (k === 'automation') return copyOf(locale, 'runsKindAutomation');
    if (k === 'report') return copyOf(locale, 'runsKindReport');
    return copyOf(locale, 'runsKindBuild');
  }

  function stateChipClass(group: UnifiedRunItem['stateGroup']): string {
    if (group === 'running') return 'gh-chip--brand';
    if (group === 'done') return 'gh-chip--success';
    if (group === 'held') return 'gh-chip--warning';
    return 'gh-chip--critical';
  }
</script>

<section class="gh-page" aria-labelledby="p12-title" data-testid="page-p12-runs">
  <header class="gh-page-header">
    <div class="gh-page-title-group">
      <Icon name="runs" size="lg" />
      <div>
        <h1 id="p12-title" class="gh-page-title">{t('page.p12.title')}</h1>
        <p class="gh-page-subtitle">{filteredItems.length} / {unifiedItems.length}</p>
      </div>
    </div>

    <button type="button" class="gh-btn gh-btn--sm" onclick={loadRuns}>
      {t('common.refresh')}
    </button>
  </header>

  <div class="gh-card">
    <div class="gh-runs-filters">
      <select class="gh-select" bind:value={projectFilter} aria-label={t('thread.new.project')}>
        <option value="all">{copyOf(locale, 'dailyLogAllProjects')}</option>
        {#each projectOptions as p (p)}
          <option value={p}>{p}</option>
        {/each}
      </select>

      <select class="gh-select" bind:value={kindFilter} aria-label="Kind" data-testid="runs-kind-filter">
        <option value="all">{copyOf(locale, 'runsKindAll')}</option>
        <option value="turn">{copyOf(locale, 'runsKindTurn')}</option>
        <option value="automation">{copyOf(locale, 'runsKindAutomation')}</option>
        <option value="report">{copyOf(locale, 'runsKindReport')}</option>
        <option value="build">{copyOf(locale, 'runsKindBuild')}</option>
      </select>

      <select class="gh-select" bind:value={stateFilter} aria-label="State" data-testid="runs-state-filter">
        <option value="all">{copyOf(locale, 'runsStateAll')}</option>
        <option value="running">{copyOf(locale, 'runsStateRunning')}</option>
        <option value="done">{copyOf(locale, 'runsStateDone')}</option>
        <option value="failed">{copyOf(locale, 'runsStateFailed')}</option>
        <option value="held">{copyOf(locale, 'runsStateHeld')}</option>
        <option value="interrupted">{copyOf(locale, 'runsStateInterrupted')}</option>
      </select>

      <input
        type="search"
        class="gh-input"
        placeholder={copyOf(locale, 'initiatorPlaceholder')}
        bind:value={initiatorQuery}
        data-testid="runs-initiator-filter"
      />
    </div>
  </div>

  {#if errorText}
    <div class="gh-card gh-card--critical" role="alert">{errorText}</div>
  {/if}

  {#if loading && unifiedItems.length === 0}
    <div class="gh-empty">{t('common.loading')}</div>
  {:else if filteredItems.length === 0}
    <div class="gh-empty">{t('runs.history.empty')}</div>
  {:else}
    <div class="gh-stack">
      {#each filteredItems as item (item.id)}
        <article class="gh-card" data-testid="run-history-row">
          <div class="gh-row gh-row--between">
            <div class="gh-row">
              <strong>{item.title}</strong>
              <span class="gh-chip">{kindLabel(item.kindKey)}</span>
              <span class="gh-chip {stateChipClass(item.stateGroup)}">{item.state}</span>
            </div>
            <div class="gh-row">
              <a
                class="gh-btn gh-btn--sm"
                href={item.source === 'build'
                  ? `${baseHref}/builds/${item.id}`
                  : `${baseHref}/runs/${item.id}`}
              >
                {t('page.p07.title')}
              </a>
              {#if item.threadId}
                <a class="gh-btn gh-btn--sm" href={`${baseHref}/threads/${item.threadId}`}>
                  {copyOf(locale, 'openThread')}
                </a>
              {/if}
            </div>
          </div>

          <div class="gh-row gh-meta">
            {#if item.projectId}
              <span>{item.projectId}</span>
            {/if}
            <span>{copyOf(locale, 'initiatorLabel')}: {item.initiator || '—'}</span>
            <span class="gh-chip" data-testid="run-route-badge">
              {copyOf(locale, 'routeLabel')}: {item.routeLabel}
            </span>
            <span>{t('run.detail.duration')}: {formatDurationMs(item.startedAt, item.endedAt)}</span>
            {#if item.costLabel}
              <span>{item.costLabel}</span>
            {/if}
            <span>{formatDateTime(item.startedAt, locale, authState.me?.clock24h ?? true)}</span>
          </div>

          {#if item.signedWithLabel}
            <div class="gh-row" data-testid="run-signed-with">
              <Icon name="signing" size="sm" />
              <span class="gh-meta">{copyOf(locale, 'signedWithLabel')}:</span>
              <span class="gh-chip gh-chip--info">{item.signedWithLabel}</span>
            </div>
          {/if}
        </article>
      {/each}
    </div>
  {/if}
</section>

<style>
  .gh-runs-filters {
    display: grid;
    grid-template-columns: 1fr;
    gap: var(--gh-space-s2);
  }

  @media (min-width: 640px) {
    .gh-runs-filters {
      grid-template-columns: repeat(4, minmax(0, 1fr));
    }
  }
</style>
