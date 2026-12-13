<script lang="ts">
  // P23 Morning brief (Dev Plan §11.1, §14.1, §22 WP-222; Feishu brief card target `/brief/[date]`).
  // Full interactive page (Level F):
  //   - Highlights, project pulse, blocked/stalled items, active shared threads, upcoming
  //   - Build queue & nodes/cloud runners summary (using dynamic route labels, zero hardcoded window times)
  //   - Missed-brief / missing-brief "Run now" (`BriefService.GenerateNow`) action
  //   - Date navigation (`Prev day`, `Today`, `Next day`, date picker), bilingual `en` & `zh-Hans`
  //   - Strictly D2 shared-only (zero private threads)

  import { create } from '@bufbuild/protobuf';
  import { onMount } from 'svelte';
  import {
    BriefService,
    GenerateNowRequestSchema,
    GetBriefRequestSchema,
    ReportState,
    type Report
  } from '$lib/gen/guildhall/v1/brief_pb';
  import {
    BuildService,
    JobState,
    ListQueueRequestSchema,
    type BuildJob,
    type QueueStatus
  } from '$lib/gen/guildhall/v1/build_pb';
  import type { CloudRunner } from '$lib/gen/guildhall/v1/cloudrunner_pb';
  import {
    ListBuildNodesRequestSchema,
    NodeState,
    type BuildNode
  } from '$lib/gen/guildhall/v1/node_pb';
  import { ListCloudRunnersRequestSchema } from '$lib/gen/guildhall/v1/cloudrunner_pb';
  import {
    GetTodayRequestSchema,
    TeamService,
    type TeamProjectToday
  } from '$lib/gen/guildhall/v1/team_pb';
  import { localeStore, tStore } from '$lib/l10n';
  import { createIdempotencyKey, parseGuildError } from '$lib/net';
  import { authStore, type AuthStore } from '$lib/state';
  import Icon from '$lib/components/Icon.svelte';
  import { copyOf } from './copy';
  import { p2p3CopyOf } from './copyP2P3';
  import {
    formatCostMicro,
    formatDateTime,
    formatRouteLabel,
    shiftDateIso,
    toDateInputValue
  } from './format';
  import { parseMorningBriefMarkdown } from './p2p3Helpers';
  import './styles.css';

  export interface MorningBriefPageData {
    readonly date: string;
    readonly brief: Report | null;
    readonly projects?: readonly TeamProjectToday[];
    readonly queueJobs?: readonly BuildJob[];
    readonly queueStatus?: QueueStatus | null;
    readonly nodes?: readonly BuildNode[];
    readonly cloudRunners?: readonly CloudRunner[];
  }

  export interface MorningBriefPageApi {
    getBrief: (date: string) => Promise<Report | null>;
    generateNow: (date: string) => Promise<Report>;
    loadSupplemental?: (date: string) => Promise<{
      projects?: readonly TeamProjectToday[];
      queueJobs?: readonly BuildJob[];
      queueStatus?: QueueStatus | null;
      nodes?: readonly BuildNode[];
      cloudRunners?: readonly CloudRunner[];
    }>;
  }

  interface Props {
    initialDate?: string;
    auth?: AuthStore;
    initialData?: MorningBriefPageData;
    api?: MorningBriefPageApi;
    baseHref?: string;
  }

  let { initialDate = '', auth = authStore, initialData, api, baseHref = '' }: Props = $props();

  let authState = $derived($auth);
  let locale = $derived($localeStore);
  let t = $derived($tStore);
  let clock24h = $derived(authState.me?.clock24h ?? true);

  let selectedDate = $state(toDateInputValue(new Date()));
  let brief = $state<Report | null>(null);
  let projects = $state<readonly TeamProjectToday[]>([]);
  let queueJobs = $state<readonly BuildJob[]>([]);
  let queueStatus = $state<QueueStatus | null>(null);
  let nodes = $state<readonly BuildNode[]>([]);
  let cloudRunners = $state<readonly CloudRunner[]>([]);

  let loading = $state(false);
  let generating = $state(false);
  let errorText = $state('');

  $effect(() => {
    if (initialData) {
      selectedDate = initialData.date || initialDate || toDateInputValue(new Date());
      brief = initialData.brief;
      projects = initialData.projects ?? [];
      queueJobs = initialData.queueJobs ?? [];
      queueStatus = initialData.queueStatus ?? null;
      nodes = initialData.nodes ?? [];
      cloudRunners = initialData.cloudRunners ?? [];
      return;
    }
    if (initialDate && /^\d{4}-\d{2}-\d{2}$/.test(initialDate)) {
      selectedDate = initialDate;
    }
  });

  function href(path: string): string {
    return `${baseHref}${path}`;
  }

  async function loadBrief(date: string): Promise<void> {
    if (initialData && !api) return;
    loading = true;
    errorText = '';
    try {
      if (api) {
        const [b, sup] = await Promise.all([
          api.getBrief(date).catch(() => null),
          api.loadSupplemental ? api.loadSupplemental(date).catch(() => null) : Promise.resolve(null)
        ]);
        brief = b;
        if (sup) {
          projects = sup.projects ?? [];
          queueJobs = sup.queueJobs ?? [];
          queueStatus = sup.queueStatus ?? null;
          nodes = sup.nodes ?? [];
          cloudRunners = sup.cloudRunners ?? [];
        }
      } else {
        const briefSvc = auth.guildClient.service(BriefService);
        const teamSvc = auth.guildClient.service(TeamService);
        const buildSvc = auth.guildClient.service(BuildService);

        const [briefRes, teamRes, queueRes] = await Promise.allSettled([
          briefSvc.getBrief(create(GetBriefRequestSchema, { date })),
          teamSvc.getToday(create(GetTodayRequestSchema, { date })),
          buildSvc.listQueue(create(ListQueueRequestSchema, { includeRecent: true }))
        ]);

        if (briefRes.status === 'fulfilled') {
          brief = briefRes.value.brief ?? null;
        } else {
          const parsedErr = parseGuildError(briefRes.reason);
          if (parsedErr.reason === 'not_found' || parsedErr.code === 5) {
            brief = null;
          } else {
            errorText = parsedErr.message;
          }
        }

        if (teamRes.status === 'fulfilled') {
          projects = teamRes.value.projects;
        }
        if (queueRes.status === 'fulfilled') {
          queueJobs = queueRes.value.jobs;
          queueStatus = queueRes.value.status ?? null;
        }

        // Optional admin node/cloud-runner enrichment (lazy import keeps route chunk lean).
        try {
          const { AdminService } = await import('$lib/gen/guildhall/v1/admin_pb');
          const adminSvc = auth.guildClient.service(AdminService);
          const [nRes, cRes] = await Promise.allSettled([
            adminSvc.listBuildNodes(create(ListBuildNodesRequestSchema, {})),
            adminSvc.listCloudRunners(create(ListCloudRunnersRequestSchema, {}))
          ]);
          if (nRes.status === 'fulfilled') nodes = nRes.value.nodes;
          if (cRes.status === 'fulfilled') cloudRunners = cRes.value.runners;
        } catch {
          // Non-admin callers gracefully skip node/cloud-runner admin lists.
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
      void loadBrief(selectedDate);
    }
  });

  function changeDate(nextDate: string): void {
    if (!nextDate) return;
    selectedDate = nextDate;
    void loadBrief(nextDate);
  }

  async function handleRunNow(): Promise<void> {
    generating = true;
    errorText = '';
    try {
      if (api) {
        brief = await api.generateNow(selectedDate);
      } else {
        const briefSvc = auth.guildClient.service(BriefService);
        const resp = await briefSvc.generateNow(
          create(GenerateNowRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            date: selectedDate
          })
        );
        if (resp.brief) {
          brief = resp.brief;
        }
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      generating = false;
    }
  }

  let parsed = $derived(parseMorningBriefMarkdown(brief?.bodyMarkdown));

  let isMissedOrRunnable = $derived(
    !brief ||
      brief.state === ReportState.MISSED ||
      brief.state === ReportState.FAILED ||
      brief.state === ReportState.PENDING
  );

  let stateChip = $derived.by(() => {
    if (!brief) return { label: p2p3CopyOf(locale, 'briefStatePending'), cls: '' };
    switch (brief.state) {
      case ReportState.READY:
        return { label: p2p3CopyOf(locale, 'briefStateReady'), cls: 'gh-chip--success' };
      case ReportState.MISSED:
        return { label: p2p3CopyOf(locale, 'briefStateMissed'), cls: 'gh-chip--warning' };
      case ReportState.GENERATING:
        return { label: p2p3CopyOf(locale, 'briefStateGenerating'), cls: 'gh-chip--info' };
      case ReportState.FAILED:
        return { label: p2p3CopyOf(locale, 'briefStateFailed'), cls: 'gh-chip--critical' };
      default:
        return { label: p2p3CopyOf(locale, 'briefStatePending'), cls: '' };
    }
  });

  let runningJobsCount = $derived(
    queueJobs.filter((j) => j.state === JobState.RUNNING || j.state === JobState.PREPARING).length
  );
  let queuedJobsCount = $derived(
    queueJobs.filter((j) => j.state === JobState.QUEUED || j.state === JobState.HELD).length
  );
  let onlineNodesCount = $derived(nodes.filter((n) => n.state === NodeState.ONLINE).length);
</script>

<section class="gh-page" aria-labelledby="p23-title" data-testid="page-p23-morning-brief">
  <header class="gh-page-header">
    <div class="gh-page-title-group">
      <Icon name="brief" size="lg" />
      <div>
        <h1 id="p23-title" class="gh-page-title">{t('brief.date', { date: selectedDate })}</h1>
        <p class="gh-page-subtitle">{p2p3CopyOf(locale, 'briefSubtitle')}</p>
      </div>
    </div>

    <div class="gh-row">
      <span class="gh-chip {stateChip.cls}" data-testid="brief-state-chip">{stateChip.label}</span>
      <span class="gh-chip">{p2p3CopyOf(locale, 'privateThreadExcludedBadge')}</span>
    </div>
  </header>

  <!-- Date navigation -->
  <div class="gh-card">
    <div class="gh-row gh-row--between">
      <div class="gh-row">
        <button
          type="button"
          class="gh-btn gh-btn--sm"
          onclick={() => changeDate(shiftDateIso(selectedDate, -1))}
          data-testid="brief-prev-day-btn"
        >
          {copyOf(locale, 'dailyLogPrevDay')}
        </button>
        <button
          type="button"
          class="gh-btn gh-btn--sm"
          onclick={() => changeDate(toDateInputValue(new Date()))}
          data-testid="brief-today-btn"
        >
          {copyOf(locale, 'dailyLogToday')}
        </button>
        <button
          type="button"
          class="gh-btn gh-btn--sm"
          onclick={() => changeDate(shiftDateIso(selectedDate, 1))}
          data-testid="brief-next-day-btn"
        >
          {copyOf(locale, 'dailyLogNextDay')}
        </button>
      </div>

      <div class="gh-row">
        <input
          type="date"
          class="gh-input gh-brief-date-input"
          value={selectedDate}
          aria-label={t('brief.title')}
          onchange={(e) => changeDate((e.currentTarget as HTMLInputElement).value)}
          data-testid="brief-date-input"
        />
        {#if brief?.generatedAt !== undefined && Number(brief.generatedAt) > 0}
          <span class="gh-meta" data-testid="brief-generated-at">
            {p2p3CopyOf(locale, 'briefGeneratedAt')}:
            {formatDateTime(brief.generatedAt, locale, clock24h)}
          </span>
        {/if}
      </div>
    </div>
  </div>

  {#if errorText}
    <div class="gh-card gh-card--critical" role="alert" data-testid="brief-error">
      {errorText}
    </div>
  {/if}

  <!-- Missed / failed / empty brief with "Run now" recovery action -->
  {#if loading && !brief}
    <div class="gh-empty">{t('common.loading')}</div>
  {:else if isMissedOrRunnable}
    <section
      class="gh-card {brief?.state === ReportState.MISSED || brief?.state === ReportState.FAILED ? 'gh-card--warning' : 'gh-card--info'}"
      data-testid="brief-missed-card"
    >
      <div class="gh-row gh-row--between">
        <div class="gh-stack">
          <strong>
            {brief?.state === ReportState.MISSED
              ? p2p3CopyOf(locale, 'briefMissedTitle')
              : t('brief.empty', { date: selectedDate })}
          </strong>
          <p class="gh-meta gh-brief-para">
            {brief?.bodyMarkdown ||
              (brief?.state === ReportState.MISSED
                ? p2p3CopyOf(locale, 'briefMissedHint')
                : p2p3CopyOf(locale, 'briefEmptyActionHint'))}
          </p>
        </div>

        <button
          type="button"
          class="gh-btn gh-btn--primary"
          disabled={generating}
          onclick={handleRunNow}
          data-testid="brief-run-now-btn"
        >
          <Icon name="runs" size="sm" />
          <span>
            {generating ? p2p3CopyOf(locale, 'briefRunningNow') : p2p3CopyOf(locale, 'briefRunNow')}
          </span>
        </button>
      </div>
    </section>
  {/if}

  <!-- Ready brief structured content -->
  {#if brief && brief.state === ReportState.READY}
    <article class="gh-card gh-card--ai" data-testid="brief-ready-body">
      {#if parsed.headline}
        <p class="gh-brief-headline" data-testid="brief-headline">{parsed.headline}</p>
      {/if}

      <div class="gh-grid gh-grid--2">
        <!-- Highlights -->
        <section class="gh-card" data-testid="brief-highlights-section">
          <h2 class="gh-section-heading">{p2p3CopyOf(locale, 'briefHighlights')}</h2>
          {#if parsed.highlights.length === 0}
            <p class="gh-meta gh-brief-para">{copyOf(locale, 'noData')}</p>
          {:else}
            <ul class="gh-brief-list">
              {#each parsed.highlights as item, i (i)}
                <li>{item}</li>
              {/each}
            </ul>
          {/if}
        </section>

        <!-- Blocked & needs attention -->
        <section
          class="gh-card {parsed.blockers.length > 0 ? 'gh-card--warning' : ''}"
          data-testid="brief-blockers-section"
        >
          <h2 class="gh-section-heading">{p2p3CopyOf(locale, 'briefBlockedStalled')}</h2>
          {#if parsed.blockers.length === 0}
            <p class="gh-meta gh-brief-para">{p2p3CopyOf(locale, 'briefNoBlockers')}</p>
          {:else}
            <ul class="gh-brief-list">
              {#each parsed.blockers as item, i (i)}
                <li>{item}</li>
              {/each}
            </ul>
          {/if}
        </section>
      </div>

      {#if parsed.activeThreads.length > 0 || parsed.upcoming.length > 0}
        <div class="gh-grid gh-grid--2">
          {#if parsed.activeThreads.length > 0}
            <section class="gh-card" data-testid="brief-active-threads-section">
              <h2 class="gh-section-heading">{p2p3CopyOf(locale, 'briefActiveThreads')}</h2>
              <ul class="gh-brief-list">
                {#each parsed.activeThreads as item, i (i)}
                  <li>{item}</li>
                {/each}
              </ul>
            </section>
          {/if}

          {#if parsed.upcoming.length > 0}
            <section class="gh-card" data-testid="brief-upcoming-section">
              <h2 class="gh-section-heading">{p2p3CopyOf(locale, 'briefUpcoming')}</h2>
              <ul class="gh-brief-list">
                {#each parsed.upcoming as item, i (i)}
                  <li>{item}</li>
                {/each}
              </ul>
            </section>
          {/if}
        </div>
      {/if}

      {#each parsed.extraSections as sec, idx (idx)}
        <section class="gh-card">
          {#if sec.heading}
            <h2 class="gh-section-heading">{sec.heading}</h2>
          {/if}
          {#each sec.paragraphs as p, pi (pi)}
            <p class="gh-brief-para">{p}</p>
          {/each}
          {#if sec.bullets.length > 0}
            <ul class="gh-brief-list">
              {#each sec.bullets as b, bi (bi)}
                <li>{b}</li>
              {/each}
            </ul>
          {/if}
        </section>
      {/each}

      {#if brief.runId}
        <div class="gh-row">
          <a class="gh-link gh-meta" href={href(`/runs/${brief.runId}`)}>
            {t('page.p07.title')} · {brief.runId}
          </a>
        </div>
      {/if}
    </article>
  {/if}

  <!-- Project pulse -->
  <section class="gh-card" aria-labelledby="p23-pulse-heading" data-testid="brief-project-pulse">
    <div class="gh-row gh-row--between">
      <h2 id="p23-pulse-heading" class="gh-section-heading">
        <span class="gh-row">
          <Icon name="projects" size="sm" />
          <span>{p2p3CopyOf(locale, 'briefProjectPulse')}</span>
        </span>
      </h2>
      <a class="gh-link gh-meta" href={href('/team')}>{p2p3CopyOf(locale, 'analyticsOpenTeam')}</a>
    </div>

    {#if projects.length === 0}
      <p class="gh-meta gh-brief-para">{p2p3CopyOf(locale, 'briefNoProjects')}</p>
    {:else}
      <div class="gh-grid gh-grid--2">
        {#each projects as proj (proj.projectId)}
          <a
            class="gh-card gh-card--tinted gh-brief-project-card"
            href={href(`/projects/${proj.projectId}`)}
            data-testid="brief-project-card"
          >
            <div class="gh-row gh-row--between">
              <strong>{proj.name || proj.projectId}</strong>
              <span class="gh-meta">{formatCostMicro(proj.spendMicro)}</span>
            </div>
            <div class="gh-row">
              <span class="gh-chip gh-chip--brand">
                {proj.turns} {p2p3CopyOf(locale, 'teamColTurns')}
              </span>
              <span class="gh-chip gh-chip--info">
                {proj.jobs} {p2p3CopyOf(locale, 'teamColJobs')}
              </span>
              {#if proj.failedJobs > 0}
                <span class="gh-chip gh-chip--critical">
                  {proj.failedJobs} {p2p3CopyOf(locale, 'analyticsFailedJobs')}
                </span>
              {/if}
            </div>
          </a>
        {/each}
      </div>
    {/if}
  </section>

  <!-- Build queue & nodes/cloud runners -->
  <section class="gh-card" aria-labelledby="p23-queue-heading" data-testid="brief-queue-nodes">
    <div class="gh-row gh-row--between">
      <h2 id="p23-queue-heading" class="gh-section-heading">
        <span class="gh-row">
          <Icon name="build-queue" size="sm" />
          <span>{p2p3CopyOf(locale, 'briefQueueAndNodes')}</span>
        </span>
      </h2>
      <div class="gh-row">
        {#if queueStatus?.paused}
          <span class="gh-chip gh-chip--warning">{p2p3CopyOf(locale, 'briefQueuePaused')}</span>
        {/if}
        <span class="gh-chip gh-chip--info">
          {p2p3CopyOf(locale, 'briefQueueRunning')}: {runningJobsCount}
        </span>
        <span class="gh-chip">
          {p2p3CopyOf(locale, 'briefQueueQueued')}: {queuedJobsCount}
        </span>
        {#if nodes.length > 0}
          <span class="gh-chip gh-chip--success">
            {p2p3CopyOf(locale, 'briefNodesOnline')}: {onlineNodesCount}/{nodes.length}
          </span>
        {/if}
        {#if cloudRunners.length > 0}
          <span class="gh-chip gh-chip--brand">
            {p2p3CopyOf(locale, 'briefCloudRunners')}: {cloudRunners.length}
          </span>
        {/if}
      </div>
    </div>

    {#if queueJobs.length === 0}
      <p class="gh-meta gh-brief-para">{p2p3CopyOf(locale, 'briefNoQueueJobs')}</p>
    {:else}
      <div class="gh-stack">
        {#each queueJobs.slice(0, 6) as job (job.id)}
          <div class="gh-row gh-row--between gh-brief-job-row" data-testid="brief-queue-job-row">
            <div class="gh-row">
              <a class="gh-link" href={href(`/builds/${job.id}`)}>
                <strong>{job.title || job.id}</strong>
              </a>
              <span class="gh-chip">{formatRouteLabel(job.route, locale)}</span>
            </div>
            <span class="gh-chip {job.state === JobState.FAILED ? 'gh-chip--critical' : job.state === JobState.SUCCEEDED ? 'gh-chip--success' : 'gh-chip--info'}">
              {JobState[job.state]}
            </span>
          </div>
        {/each}
      </div>
    {/if}
  </section>

  <p class="gh-meta">{p2p3CopyOf(locale, 'sharedThreadsOnlyNote')}</p>
</section>

<style>
  .gh-brief-date-input {
    width: auto;
  }

  .gh-brief-headline {
    margin: 0;
    font-size: var(--gh-type-body-size);
    line-height: var(--gh-type-body-line-height);
    font-weight: var(--gh-font-weight-medium);
    color: var(--gh-color-text-primary);
  }

  .gh-brief-para {
    margin: 0;
  }

  .gh-brief-list {
    margin: 0;
    padding-left: var(--gh-space-s5);
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s1);
    font-size: var(--gh-type-body-compact-size);
    line-height: var(--gh-type-body-compact-line-height);
  }

  .gh-brief-project-card {
    text-decoration: none;
    color: inherit;
  }

  .gh-brief-job-row {
    padding: var(--gh-space-s2) var(--gh-space-s3);
    border-radius: var(--gh-radius-button);
    border: 1px solid var(--gh-color-border-default);
    background: var(--gh-color-surface-primary);
  }
</style>
