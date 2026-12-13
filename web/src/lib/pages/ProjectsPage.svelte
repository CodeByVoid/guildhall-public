<script lang="ts">
  // P03 Projects (Dev Plan §11.1, §14.1).
  // Searchable & filterable project cards showing department, stage, repo count,
  // active threads count, and open builds/PR badges.

  import { create } from '@bufbuild/protobuf';
  import { onMount } from 'svelte';
  import {
    BuildService,
    JobState,
    ListQueueRequestSchema,
    type BuildJob
  } from '$lib/gen/guildhall/v1/build_pb';
  import {
    ListProjectsRequestSchema,
    ProjectService,
    type Project
  } from '$lib/gen/guildhall/v1/project_pb';
  import {
    ListThreadsRequestSchema,
    ThreadService,
    ThreadStatus,
    type Thread
  } from '$lib/gen/guildhall/v1/thread_pb';
  import { localeStore, tStore } from '$lib/l10n';
  import { parseGuildError } from '$lib/net';
  import { authStore, type AuthStore } from '$lib/state';
  import Icon from '$lib/components/Icon.svelte';
  import { copyOf } from './copy';
  import './styles.css';

  export interface ProjectCardStats {
    readonly activeThreads: number;
    readonly openBuilds: number;
    readonly openPrs: number;
  }

  export interface ProjectsPageData {
    readonly projects: readonly Project[];
    readonly statsByProject?: Readonly<Record<string, ProjectCardStats>>;
  }

  export interface ProjectsPageApi {
    listProjects: (query: string) => Promise<readonly Project[]>;
    listThreads?: () => Promise<readonly Thread[]>;
    listBuilds?: () => Promise<readonly BuildJob[]>;
  }

  interface Props {
    auth?: AuthStore;
    initialData?: ProjectsPageData;
    api?: ProjectsPageApi;
    baseHref?: string;
  }

  let { auth = authStore, initialData, api, baseHref = '' }: Props = $props();

  let locale = $derived($localeStore);
  let t = $derived($tStore);

  let projects = $state<readonly Project[]>([]);
  let statsMap = $state<Record<string, ProjectCardStats>>({});
  let query = $state('');
  let departmentFilter = $state('all');
  let stageFilter = $state('all');
  let loading = $state(false);
  let errorText = $state('');

  $effect(() => {
    if (!initialData) return;
    projects = initialData.projects;
    statsMap = { ...(initialData.statsByProject ?? {}) };
  });

  function href(path: string): string {
    return `${baseHref}${path}`;
  }

  function computeStats(
    list: readonly Project[],
    threads: readonly Thread[],
    jobs: readonly BuildJob[]
  ): Record<string, ProjectCardStats> {
    const out: Record<string, ProjectCardStats> = {};
    for (const p of list) {
      out[p.id] = { activeThreads: 0, openBuilds: 0, openPrs: 0 };
    }
    for (const th of threads) {
      if (!th.projectId || !out[th.projectId]) continue;
      if (th.status !== ThreadStatus.ARCHIVED && th.status !== ThreadStatus.DONE) {
        out[th.projectId] = {
          ...out[th.projectId],
          activeThreads: out[th.projectId].activeThreads + 1
        };
      }
      if (th.branch) {
        out[th.projectId] = {
          ...out[th.projectId],
          openPrs: out[th.projectId].openPrs + 1
        };
      }
    }
    for (const job of jobs) {
      if (!job.projectId || !out[job.projectId]) continue;
      if (
        job.state === JobState.QUEUED ||
        job.state === JobState.HELD ||
        job.state === JobState.PREPARING ||
        job.state === JobState.RUNNING
      ) {
        out[job.projectId] = {
          ...out[job.projectId],
          openBuilds: out[job.projectId].openBuilds + 1
        };
      }
    }
    return out;
  }

  async function loadProjects(): Promise<void> {
    if (initialData && !api) return;
    loading = true;
    errorText = '';
    try {
      if (api) {
        const [projList, thList, jobList] = await Promise.all([
          api.listProjects(query),
          api.listThreads ? api.listThreads() : Promise.resolve([]),
          api.listBuilds ? api.listBuilds() : Promise.resolve([])
        ]);
        projects = projList;
        if (!initialData?.statsByProject) {
          statsMap = computeStats(projList, thList, jobList);
        }
      } else {
        const projSvc = auth.guildClient.service(ProjectService);
        const threadSvc = auth.guildClient.service(ThreadService);
        const buildSvc = auth.guildClient.service(BuildService);
        const [projResp, thResp, qResp] = await Promise.all([
          projSvc.listProjects(create(ListProjectsRequestSchema, { query: '' })),
          threadSvc.listThreads(create(ListThreadsRequestSchema, { pageSize: 100 })),
          buildSvc.listQueue(create(ListQueueRequestSchema, { includeRecent: false }))
        ]);
        projects = projResp.projects;
        statsMap = computeStats(projResp.projects, thResp.threads, qResp.jobs);
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      loading = false;
    }
  }

  onMount(() => {
    if (!initialData) {
      void loadProjects();
    }
  });

  let departments = $derived(
    Array.from(new Set(projects.map((p) => p.departmentId).filter(Boolean))).sort()
  );
  let stages = $derived(
    Array.from(new Set(projects.map((p) => p.stage).filter(Boolean))).sort()
  );

  let filteredProjects = $derived.by(() => {
    const q = query.trim().toLowerCase();
    return projects.filter((p) => {
      if (departmentFilter !== 'all' && p.departmentId !== departmentFilter) return false;
      if (stageFilter !== 'all' && p.stage !== stageFilter) return false;
      if (!q) return true;
      return (
        p.name.toLowerCase().includes(q) ||
        p.id.toLowerCase().includes(q) ||
        p.stage.toLowerCase().includes(q) ||
        p.departmentId.toLowerCase().includes(q) ||
        p.repositoryIds.some((r) => r.toLowerCase().includes(q))
      );
    });
  });
</script>

<section class="gh-page" aria-labelledby="p03-projects-title" data-testid="page-p03-projects">
  <header class="gh-page-header">
    <div class="gh-page-title-group">
      <Icon name="projects" size="lg" />
      <div>
        <h1 id="p03-projects-title" class="gh-page-title">{t('page.p03.title')}</h1>
        <p class="gh-page-subtitle">{filteredProjects.length} / {projects.length}</p>
      </div>
    </div>

    <a class="gh-btn gh-btn--primary" href={href('/threads/new')}>
      <Icon name="thread" size="sm" />
      <span>{copyOf(locale, 'newThread')}</span>
    </a>
  </header>

  <div class="gh-card">
    <div class="gh-filters">
      <input
        type="search"
        class="gh-input"
        placeholder={copyOf(locale, 'searchProjects')}
        aria-label={copyOf(locale, 'searchProjects')}
        bind:value={query}
        data-testid="projects-search-input"
      />
      <select
        class="gh-select"
        aria-label={copyOf(locale, 'departmentLabel')}
        bind:value={departmentFilter}
        data-testid="projects-dept-filter"
      >
        <option value="all">{copyOf(locale, 'allDepartments')}</option>
        {#each departments as dept (dept)}
          <option value={dept}>{dept}</option>
        {/each}
      </select>
      <select
        class="gh-select"
        aria-label={copyOf(locale, 'stageLabel')}
        bind:value={stageFilter}
        data-testid="projects-stage-filter"
      >
        <option value="all">{copyOf(locale, 'allStages')}</option>
        {#each stages as st (st)}
          <option value={st}>{st}</option>
        {/each}
      </select>
    </div>
  </div>

  {#if errorText}
    <div class="gh-card gh-card--critical" role="alert">
      <div class="gh-row gh-row--between">
        <span>{errorText}</span>
        <button type="button" class="gh-btn gh-btn--sm" onclick={loadProjects}>
          {t('common.retry')}
        </button>
      </div>
    </div>
  {/if}

  {#if loading && projects.length === 0}
    <div class="gh-empty">{t('common.loading')}</div>
  {:else if projects.length === 0}
    <div class="gh-empty">{t('projects.empty')}</div>
  {:else if filteredProjects.length === 0}
    <div class="gh-empty">{copyOf(locale, 'noMatchingProjects')}</div>
  {:else}
    <div class="gh-grid gh-grid--2">
      {#each filteredProjects as project (project.id)}
        {@const stats = statsMap[project.id] ?? { activeThreads: 0, openBuilds: 0, openPrs: 0 }}
        <article class="gh-card" data-testid="project-card">
          <div class="gh-row gh-row--between">
            <a class="gh-project-name" href={href(`/projects/${project.id}`)}>
              {project.name}
            </a>
            {#if project.stage}
              <span class="gh-chip gh-chip--brand">{project.stage}</span>
            {/if}
          </div>

          <div class="gh-row">
            {#if project.departmentId}
              <span class="gh-chip">{copyOf(locale, 'departmentLabel')}: {project.departmentId}</span>
            {/if}
            {#if project.defaultBackend}
              <span class="gh-chip gh-chip--ai">{project.defaultBackend}</span>
            {/if}
            <span class="gh-chip">
              {copyOf(locale, 'reposCount')}: {project.repositoryIds.length}
            </span>
          </div>

          {#if project.repositoryIds.length > 0}
            <div class="gh-row">
              {#each project.repositoryIds as repo (repo)}
                <span class="gh-meta gh-mono">{repo}</span>
              {/each}
            </div>
          {/if}

          <div class="gh-row">
            <span class="gh-chip gh-chip--info">
              {copyOf(locale, 'openThreads')}: {stats.activeThreads}
            </span>
            <span class="gh-chip {stats.openBuilds > 0 ? 'gh-chip--warning' : ''}">
              {copyOf(locale, 'openBuilds')}: {stats.openBuilds}
            </span>
            <span class="gh-chip">
              {copyOf(locale, 'openPrs')}: {stats.openPrs}
            </span>
          </div>

          <div class="gh-row gh-row--between">
            <a class="gh-btn gh-btn--sm" href={href(`/projects/${project.id}`)}>
              {t('page.p04.title')}
            </a>
            <a class="gh-btn gh-btn--sm" href={href(`/projects/${project.id}/board`)}>
              <Icon name="board" size="sm" />
              <span>{t('project.overview.board')}</span>
            </a>
          </div>
        </article>
      {/each}
    </div>
  {/if}
</section>

<style>
  .gh-filters {
    display: grid;
    grid-template-columns: 1fr;
    gap: var(--gh-space-s2);
  }

  @media (min-width: 640px) {
    .gh-filters {
      grid-template-columns: 2fr 1fr 1fr;
    }
  }

  .gh-project-name {
    color: var(--gh-color-text-primary);
    font-size: var(--gh-type-headline-size);
    font-weight: var(--gh-font-weight-semibold);
    text-decoration: none;
  }

  .gh-project-name:hover {
    color: var(--gh-color-brand-primary);
    text-decoration: underline;
  }
</style>
