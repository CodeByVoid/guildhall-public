<script lang="ts">
  // P14 Project & Org Analytics — H5 read-only view (Level R) (Dev Plan §11.1, §14.1, WP-222).
  // - Read-only desktop continuation banner ("Continue in the desktop app" / "请在桌面端继续")
  // - Delivery velocity across shared projects (D2 private-thread-excluded metrics)
  // - Build queue wait & execution latency (p50 / p95)
  // - Cloud & node route breakdown (`hub`, `node: {name}`, `cloud: {runner}`, window)
  // - Zero mutation controls; zero budget warnings when budgets are Unlimited (R50)

  import { create } from '@bufbuild/protobuf';
  import { onMount } from 'svelte';
  import {
    BuildService,
    JobState,
    ListQueueRequestSchema,
    type BuildJob
  } from '$lib/gen/guildhall/v1/build_pb';
  import {
    GetTodayRequestSchema,
    TeamService,
    type TeamMemberToday,
    type TeamProjectToday
  } from '$lib/gen/guildhall/v1/team_pb';
  import { localeStore, tStore } from '$lib/l10n';
  import { parseGuildError } from '$lib/net';
  import { authStore, type AuthStore } from '$lib/state';
  import Icon from '$lib/components/Icon.svelte';
  import ReadOnlyDesktopBanner from './ReadOnlyDesktopBanner.svelte';
  import { p2p3CopyOf } from './copyP2P3';
  import { formatCostMicro, formatRouteLabel, toDateInputValue } from './format';
  import { computePercentileMs, formatLatencyMs } from './p2p3Helpers';
  import './styles.css';

  export interface AnalyticsPageData {
    readonly date: string;
    readonly projects: readonly TeamProjectToday[];
    readonly members?: readonly TeamMemberToday[];
    readonly jobs: readonly BuildJob[];
  }

  export interface AnalyticsPageApi {
    loadAnalytics: (date: string) => Promise<AnalyticsPageData>;
  }

  interface Props {
    initialDate?: string;
    auth?: AuthStore;
    initialData?: AnalyticsPageData;
    api?: AnalyticsPageApi;
    baseHref?: string;
  }

  let { initialDate = '', auth = authStore, initialData, api, baseHref = '' }: Props = $props();

  let locale = $derived($localeStore);
  let t = $derived($tStore);

  let selectedDate = $state(toDateInputValue(new Date()));
  let projects = $state<readonly TeamProjectToday[]>([]);
  let members = $state<readonly TeamMemberToday[]>([]);
  let jobs = $state<readonly BuildJob[]>([]);
  let loading = $state(false);
  let errorText = $state('');

  $effect(() => {
    if (initialData) {
      selectedDate = initialData.date || toDateInputValue(new Date());
      projects = initialData.projects;
      members = initialData.members ?? [];
      jobs = initialData.jobs;
      return;
    }
    if (initialDate && /^\d{4}-\d{2}-\d{2}$/.test(initialDate)) {
      selectedDate = initialDate;
    }
  });

  function href(path: string): string {
    return `${baseHref}${path}`;
  }

  async function loadAnalytics(date: string): Promise<void> {
    if (initialData && !api) return;
    loading = true;
    errorText = '';
    try {
      if (api) {
        const res = await api.loadAnalytics(date);
        selectedDate = res.date || date;
        projects = res.projects;
        members = res.members ?? [];
        jobs = res.jobs;
      } else {
        const teamSvc = auth.guildClient.service(TeamService);
        const buildSvc = auth.guildClient.service(BuildService);
        const [teamRes, queueRes] = await Promise.allSettled([
          teamSvc.getToday(create(GetTodayRequestSchema, { date })),
          buildSvc.listQueue(create(ListQueueRequestSchema, { includeRecent: true }))
        ]);
        if (teamRes.status === 'fulfilled') {
          projects = teamRes.value.projects;
          members = teamRes.value.members;
        } else {
          errorText = parseGuildError(teamRes.reason).message;
        }
        if (queueRes.status === 'fulfilled') {
          jobs = queueRes.value.jobs;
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
      void loadAnalytics(selectedDate);
    }
  });

  // Delivery velocity aggregates (shared threads only, D2)
  let totalTurns = $derived(projects.reduce((acc, p) => acc + p.turns, 0));
  let totalProjectJobs = $derived(projects.reduce((acc, p) => acc + p.jobs, 0));
  let totalFailedProjectJobs = $derived(projects.reduce((acc, p) => acc + p.failedJobs, 0));
  let totalSpendMicro = $derived(projects.reduce((acc, p) => acc + p.spendMicro, 0n));

  let finishedJobs = $derived(
    jobs.filter((j) => j.state === JobState.SUCCEEDED || j.state === JobState.FAILED)
  );
  let succeededJobs = $derived(jobs.filter((j) => j.state === JobState.SUCCEEDED).length);
  let successRatePct = $derived(
    finishedJobs.length > 0 ? Math.round((succeededJobs / finishedJobs.length) * 100) : null
  );

  // Build queue wait latency p50 / p95
  let waitSamplesMs = $derived(
    jobs
      .filter((j) => j.startedAt !== undefined && Number(j.startedAt) >= Number(j.enqueuedAt))
      .map((j) => Number(j.startedAt) - Number(j.enqueuedAt))
  );
  let execSamplesMs = $derived(
    jobs
      .filter(
        (j) =>
          j.startedAt !== undefined &&
          j.endedAt !== undefined &&
          Number(j.endedAt) >= Number(j.startedAt)
      )
      .map((j) => Number(j.endedAt) - Number(j.startedAt))
  );

  let waitP50 = $derived(computePercentileMs(waitSamplesMs, 50));
  let waitP95 = $derived(computePercentileMs(waitSamplesMs, 95));
  let execP50 = $derived(computePercentileMs(execSamplesMs, 50));
  let execP95 = $derived(computePercentileMs(execSamplesMs, 95));

  // Cloud / node / hub route breakdown
  let routeBreakdown = $derived.by(() => {
    const counts = new Map<string, { label: string; count: number; failed: number }>();
    for (const job of jobs) {
      const label = formatRouteLabel(job.route, locale);
      const cur = counts.get(label) ?? { label, count: 0, failed: 0 };
      cur.count += 1;
      if (job.state === JobState.FAILED) cur.failed += 1;
      counts.set(label, cur);
    }
    return [...counts.values()].sort((a, b) => b.count - a.count);
  });
</script>

<section class="gh-page" aria-labelledby="p14-title" data-testid="page-p14-analytics">
  <header class="gh-page-header">
    <div class="gh-page-title-group">
      <Icon name="diagnostics" size="lg" />
      <div>
        <h1 id="p14-title" class="gh-page-title">{p2p3CopyOf(locale, 'analyticsTitle')}</h1>
        <p class="gh-page-subtitle">{p2p3CopyOf(locale, 'analyticsSubtitle')}</p>
      </div>
    </div>

    <div class="gh-row">
      <span class="gh-chip">{selectedDate}</span>
      <span class="gh-chip gh-chip--info" data-testid="analytics-d2-badge">
        {p2p3CopyOf(locale, 'privateThreadExcludedBadge')}
      </span>
    </div>
  </header>

  <ReadOnlyDesktopBanner
    desktopUrl="guildhall://analytics"
    hint={p2p3CopyOf(locale, 'desktopEditHint')}
  />

  {#if errorText}
    <div class="gh-card gh-card--critical" role="alert">{errorText}</div>
  {/if}

  {#if loading && projects.length === 0 && jobs.length === 0}
    <div class="gh-empty">{t('common.loading')}</div>
  {:else}
    <!-- Delivery velocity KPIs -->
    <section class="gh-card" aria-labelledby="p14-velocity-heading" data-testid="analytics-velocity">
      <div class="gh-row gh-row--between">
        <h2 id="p14-velocity-heading" class="gh-section-heading">
          {p2p3CopyOf(locale, 'analyticsVelocityTitle')}
        </h2>
        <span class="gh-meta">{p2p3CopyOf(locale, 'sharedThreadsOnlyNote')}</span>
      </div>

      <div class="gh-grid gh-grid--auto">
        <div class="gh-card gh-card--tinted">
          <span class="gh-meta">{p2p3CopyOf(locale, 'analyticsSharedTurns')}</span>
          <strong class="gh-stat-value" data-testid="analytics-total-turns">{totalTurns}</strong>
        </div>
        <div class="gh-card gh-card--tinted">
          <span class="gh-meta">{p2p3CopyOf(locale, 'analyticsBuildsToday')}</span>
          <strong class="gh-stat-value">{Math.max(totalProjectJobs, jobs.length)}</strong>
        </div>
        <div class="gh-card gh-card--tinted">
          <span class="gh-meta">{p2p3CopyOf(locale, 'analyticsSuccessRate')}</span>
          <strong class="gh-stat-value">
            {successRatePct !== null ? `${successRatePct}%` : '—'}
          </strong>
        </div>
        <div class="gh-card gh-card--tinted">
          <span class="gh-meta">{p2p3CopyOf(locale, 'analyticsActiveProjects')}</span>
          <strong class="gh-stat-value">{projects.length}</strong>
        </div>
        <div class="gh-card gh-card--tinted">
          <span class="gh-meta">{p2p3CopyOf(locale, 'teamColSpend')}</span>
          <strong class="gh-stat-value">{formatCostMicro(totalSpendMicro)}</strong>
        </div>
        <div class="gh-card gh-card--tinted">
          <span class="gh-meta">{t('team.dashboard.today')}</span>
          <strong class="gh-stat-value">
            {t('team.dashboard.activeMembers', { n: members.length })}
          </strong>
        </div>
      </div>
    </section>

    <!-- Build queue p50 / p95 latency -->
    <section class="gh-card" aria-labelledby="p14-queue-heading" data-testid="analytics-queue-latency">
      <div class="gh-row gh-row--between">
        <h2 id="p14-queue-heading" class="gh-section-heading">
          {p2p3CopyOf(locale, 'analyticsQueueLatencyTitle')}
        </h2>
        <span class="gh-chip">
          {p2p3CopyOf(locale, 'analyticsSampleCount')}: {waitSamplesMs.length}
        </span>
      </div>

      {#if waitSamplesMs.length === 0}
        <p class="gh-meta gh-analytics-para">{p2p3CopyOf(locale, 'analyticsInsufficientSamples')}</p>
      {:else}
        <div class="gh-grid gh-grid--auto">
          <div class="gh-card gh-card--tinted">
            <span class="gh-meta">{p2p3CopyOf(locale, 'analyticsQueueP50')}</span>
            <strong class="gh-stat-value" data-testid="analytics-wait-p50">
              {formatLatencyMs(waitP50)}
            </strong>
          </div>
          <div class="gh-card gh-card--tinted">
            <span class="gh-meta">{p2p3CopyOf(locale, 'analyticsQueueP95')}</span>
            <strong class="gh-stat-value" data-testid="analytics-wait-p95">
              {formatLatencyMs(waitP95)}
            </strong>
          </div>
          <div class="gh-card gh-card--tinted">
            <span class="gh-meta">{p2p3CopyOf(locale, 'analyticsExecP50')}</span>
            <strong class="gh-stat-value">{formatLatencyMs(execP50)}</strong>
          </div>
          <div class="gh-card gh-card--tinted">
            <span class="gh-meta">{p2p3CopyOf(locale, 'analyticsExecP95')}</span>
            <strong class="gh-stat-value">{formatLatencyMs(execP95)}</strong>
          </div>
        </div>
      {/if}
    </section>

    <!-- Cloud & node route breakdown -->
    <section class="gh-card" aria-labelledby="p14-routes-heading" data-testid="analytics-route-breakdown">
      <h2 id="p14-routes-heading" class="gh-section-heading">
        {p2p3CopyOf(locale, 'analyticsRouteBreakdownTitle')}
      </h2>

      {#if routeBreakdown.length === 0}
        <p class="gh-meta gh-analytics-para">{p2p3CopyOf(locale, 'briefNoQueueJobs')}</p>
      {:else}
        <div class="gh-stack">
          {#each routeBreakdown as row (row.label)}
            <div class="gh-row gh-row--between gh-analytics-row" data-testid="analytics-route-row">
              <strong>{row.label}</strong>
              <div class="gh-row">
                <span class="gh-chip gh-chip--info">
                  {row.count} {p2p3CopyOf(locale, 'analyticsRouteJobs')}
                </span>
                {#if row.failed > 0}
                  <span class="gh-chip gh-chip--critical">
                    {row.failed} {p2p3CopyOf(locale, 'analyticsFailedJobs')}
                  </span>
                {/if}
              </div>
            </div>
          {/each}
        </div>
      {/if}
    </section>

    <!-- Per-project shared throughput -->
    <section class="gh-card" aria-labelledby="p14-projects-heading" data-testid="analytics-projects">
      <div class="gh-row gh-row--between">
        <h2 id="p14-projects-heading" class="gh-section-heading">
          {p2p3CopyOf(locale, 'analyticsProjectTableTitle')}
        </h2>
        <div class="gh-row">
          <a class="gh-btn gh-btn--sm" href={href('/team')}>
            {p2p3CopyOf(locale, 'analyticsOpenTeam')}
          </a>
          <a class="gh-btn gh-btn--sm" href={href('/ledger')}>
            {p2p3CopyOf(locale, 'analyticsOpenLedger')}
          </a>
        </div>
      </div>

      {#if projects.length === 0}
        <p class="gh-meta gh-analytics-para">{p2p3CopyOf(locale, 'teamNoProjects')}</p>
      {:else}
        <div class="gh-stack">
          {#each projects as proj (proj.projectId)}
            <div class="gh-row gh-row--between gh-analytics-row" data-testid="analytics-project-row">
              <div class="gh-row">
                <a class="gh-link" href={href(`/projects/${proj.projectId}`)}>
                  <strong>{proj.name || proj.projectId}</strong>
                </a>
                <span class="gh-meta gh-mono">{proj.projectId}</span>
              </div>
              <div class="gh-row">
                <span class="gh-chip gh-chip--brand">
                  {proj.turns} {p2p3CopyOf(locale, 'teamColTurns')}
                </span>
                <span class="gh-chip gh-chip--info">
                  {proj.jobs} {p2p3CopyOf(locale, 'teamColJobs')}
                </span>
                {#if proj.failedJobs > 0 || totalFailedProjectJobs < 0}
                  <span class="gh-chip gh-chip--critical">
                    {proj.failedJobs} {p2p3CopyOf(locale, 'analyticsFailedJobs')}
                  </span>
                {/if}
                <span class="gh-meta">{formatCostMicro(proj.spendMicro)}</span>
              </div>
            </div>
          {/each}
        </div>
      {/if}
    </section>
  {/if}
</section>

<style>
  .gh-stat-value {
    font-size: var(--gh-type-headline-size);
    line-height: var(--gh-type-headline-line-height);
    color: var(--gh-color-text-primary);
  }

  .gh-analytics-para {
    margin: 0;
  }

  .gh-analytics-row {
    padding: var(--gh-space-s2) var(--gh-space-s3);
    border-radius: var(--gh-radius-button);
    border: 1px solid var(--gh-color-border-default);
    background: var(--gh-color-surface-primary);
  }
</style>
