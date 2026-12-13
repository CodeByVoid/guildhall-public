<script lang="ts">
  // P04 Project overview (Dev Plan §11.1, §14.1, R50).
  // Project header, caller role badge, filterable threads (All / Active / Shared / My Private /
  // Archived), active branch locks, recent builds & PRs, links to P06 New thread and P22 Board.

  import { create } from '@bufbuild/protobuf';
  import { onMount } from 'svelte';
  import {
    BuildService,
    JobState,
    ListQueueRequestSchema,
    type BuildJob
  } from '$lib/gen/guildhall/v1/build_pb';
  import { Role } from '$lib/gen/guildhall/v1/common_pb';
  import {
    GetOverviewRequestSchema,
    ProjectService,
    type GetOverviewResponse
  } from '$lib/gen/guildhall/v1/project_pb';
  import {
    ListThreadsRequestSchema,
    ThreadService,
    ThreadStatus,
    ThreadVisibility,
    type Thread
  } from '$lib/gen/guildhall/v1/thread_pb';
  import { localeStore, tStore } from '$lib/l10n';
  import { parseGuildError } from '$lib/net';
  import { authStore, type AuthStore } from '$lib/state';
  import Icon from '$lib/components/Icon.svelte';
  import { copyOf } from './copy';
  import { formatBudgetCap, formatCostMicro, formatRouteLabel, formatSigningLabel } from './format';
  import './styles.css';

  export interface BranchLockInfo {
    readonly resource: string;
    readonly holder: string;
    readonly state: 'held' | 'waiting';
    readonly threadId?: string;
  }

  export interface ProjectOverviewData {
    readonly overview: GetOverviewResponse;
    readonly threads: readonly Thread[];
    readonly builds: readonly BuildJob[];
    readonly locks?: readonly BranchLockInfo[];
  }

  export interface ProjectOverviewApi {
    getOverview: (projectId: string) => Promise<GetOverviewResponse>;
    listThreads: (projectId: string) => Promise<readonly Thread[]>;
    listBuilds: (projectId: string) => Promise<readonly BuildJob[]>;
  }

  interface Props {
    projectId: string;
    auth?: AuthStore;
    initialData?: ProjectOverviewData;
    api?: ProjectOverviewApi;
    baseHref?: string;
  }

  let { projectId, auth = authStore, initialData, api, baseHref = '' }: Props = $props();

  let authState = $derived($auth);
  let locale = $derived($localeStore);
  let t = $derived($tStore);

  type ThreadFilter = 'all' | 'active' | 'shared' | 'private' | 'archived';

  let overview = $state<GetOverviewResponse | null>(null);
  let threads = $state<readonly Thread[]>([]);
  let builds = $state<readonly BuildJob[]>([]);
  let locks = $state<readonly BranchLockInfo[]>([]);
  let threadFilter = $state<ThreadFilter>('all');
  let loading = $state(false);
  let errorText = $state('');

  $effect(() => {
    if (!initialData) return;
    overview = initialData.overview;
    threads = initialData.threads;
    builds = initialData.builds;
    locks = initialData.locks ?? [];
  });

  function href(path: string): string {
    return `${baseHref}${path}`;
  }

  async function loadOverview(): Promise<void> {
    if (initialData && !api) return;
    loading = true;
    errorText = '';
    try {
      if (api) {
        const [ov, th, b] = await Promise.all([
          api.getOverview(projectId),
          api.listThreads(projectId),
          api.listBuilds(projectId)
        ]);
        overview = ov;
        threads = th;
        builds = b;
      } else {
        const projSvc = auth.guildClient.service(ProjectService);
        const threadSvc = auth.guildClient.service(ThreadService);
        const buildSvc = auth.guildClient.service(BuildService);
        const [ovResp, thResp, qResp] = await Promise.all([
          projSvc.getOverview(create(GetOverviewRequestSchema, { projectId })),
          threadSvc.listThreads(create(ListThreadsRequestSchema, { projectId, pageSize: 100 })),
          buildSvc.listQueue(create(ListQueueRequestSchema, { projectId, includeRecent: true }))
        ]);
        overview = ovResp;
        threads = thResp.threads;
        builds = qResp.jobs;
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      loading = false;
    }
  }

  onMount(() => {
    if (!initialData) {
      void loadOverview();
    }
  });

  function roleLabel(role: Role): string {
    switch (role) {
      case Role.SUPER_ADMIN:
        return t('role.super_admin');
      case Role.ADMIN:
        return t('role.admin');
      case Role.EXECUTIVE:
        return t('role.executive');
      case Role.RELEASE_MANAGER:
        return t('role.release_manager');
      case Role.DEPT_LEAD:
        return t('role.dept_lead');
      case Role.LEAD:
        return t('role.lead');
      case Role.DEVELOPER:
        return t('role.developer');
      case Role.BUILDER:
        return t('role.builder');
      default:
        return t('role.member');
    }
  }

  let callerRoleBadge = $derived.by(() => {
    const memberId = authState.me?.member?.id || authState.session?.memberId || '';
    const pm = overview?.members.find((m) => m.member?.memberId === memberId);
    if (pm?.roles && pm.roles.length > 0) {
      const highest = Math.max(...pm.roles);
      return roleLabel(highest as Role);
    }
    if (authState.me?.roles && authState.me.roles.length > 0) {
      const highest = Math.max(...authState.me.roles.map((r) => r.role));
      return roleLabel(highest as Role);
    }
    return t('role.member');
  });

  let derivedLocks = $derived.by((): readonly BranchLockInfo[] => {
    if (locks.length > 0) return locks;
    return threads
      .filter((th) => th.branch && th.status === ThreadStatus.RUNNING)
      .map((th) => ({
        resource: `branch:${th.branch}`,
        holder: th.creatorId || th.id,
        state: 'held' as const,
        threadId: th.id
      }));
  });

  let filteredThreads = $derived.by(() => {
    return threads.filter((th) => {
      if (threadFilter === 'active') {
        return th.status !== ThreadStatus.ARCHIVED && th.status !== ThreadStatus.DONE;
      }
      if (threadFilter === 'shared') {
        return th.visibility === ThreadVisibility.SHARED;
      }
      if (threadFilter === 'private') {
        return th.visibility === ThreadVisibility.PRIVATE;
      }
      if (threadFilter === 'archived') {
        return th.status === ThreadStatus.ARCHIVED || th.status === ThreadStatus.DONE;
      }
      return true;
    });
  });

  function jobChipClass(state: JobState): string {
    if (state === JobState.RUNNING) return 'gh-chip--brand';
    if (state === JobState.SUCCEEDED) return 'gh-chip--success';
    if (state === JobState.HELD) return 'gh-chip--warning';
    if (state === JobState.FAILED || state === JobState.INTERRUPTED) return 'gh-chip--critical';
    return '';
  }
</script>

<section class="gh-page" aria-labelledby="p04-title" data-testid="page-p04-project-overview">
  <header class="gh-page-header">
    <div class="gh-page-title-group">
      <Icon name="projects" size="lg" />
      <div>
        <h1 id="p04-title" class="gh-page-title">
          {overview?.project?.name || projectId}
        </h1>
        <div class="gh-row">
          {#if overview?.project?.stage}
            <span class="gh-chip gh-chip--brand">{overview.project.stage}</span>
          {/if}
          {#if overview?.project?.departmentId}
            <span class="gh-chip">{overview.project.departmentId}</span>
          {/if}
          <span class="gh-chip gh-chip--info" data-testid="project-role-badge">
            {copyOf(locale, 'yourRole')}: {callerRoleBadge}
          </span>
        </div>
      </div>
    </div>

    <div class="gh-row">
      <a
        class="gh-btn gh-btn--primary"
        href={href(`/threads/new?project=${encodeURIComponent(projectId)}`)}
        data-testid="project-new-thread-link"
      >
        <Icon name="thread" size="sm" />
        <span>{copyOf(locale, 'newThread')}</span>
      </a>
      <a
        class="gh-btn"
        href={href(`/projects/${encodeURIComponent(projectId)}/board`)}
        data-testid="project-board-link"
      >
        <Icon name="board" size="sm" />
        <span>{t('project.overview.board')}</span>
      </a>
      <a
        class="gh-btn"
        href={href(`/projects/${encodeURIComponent(projectId)}/archive`)}
        data-testid="project-archive-link"
      >
        <Icon name="archive" size="sm" />
        <span>{t('archive.title')}</span>
      </a>
    </div>
  </header>

  {#if errorText}
    <div class="gh-card gh-card--critical" role="alert">
      <div class="gh-row gh-row--between">
        <span>{errorText}</span>
        <button type="button" class="gh-btn gh-btn--sm" onclick={loadOverview}>
          {t('common.retry')}
        </button>
      </div>
    </div>
  {/if}

  {#if overview}
    <div class="gh-stats-strip">
      <div class="gh-card">
        <span class="gh-meta">{copyOf(locale, 'openThreads')}</span>
        <strong>{overview.openThreads}</strong>
      </div>
      <div class="gh-card">
        <span class="gh-meta">{t('project.overview.builds')}</span>
        <strong>{overview.queuedJobs}</strong>
      </div>
      <div class="gh-card">
        <span class="gh-meta">{t('project.overview.backlog')}</span>
        <strong>{overview.openBacklogItems}</strong>
      </div>
      <div class="gh-card">
        <span class="gh-meta">{copyOf(locale, 'projectBudget')}</span>
        <strong data-testid="project-budget-cap">
          {formatCostMicro(overview.spendMicro)} / {formatBudgetCap(overview.capMicro, locale)}
        </strong>
      </div>
    </div>
  {/if}

  <!-- Filterable threads -->
  <section class="gh-card" aria-labelledby="p04-threads-heading">
    <div class="gh-section-heading">
      <span id="p04-threads-heading">{t('project.overview.threads')}</span>
      <span class="gh-meta">{filteredThreads.length}</span>
    </div>

    <div class="gh-tabs" role="tablist" aria-label={t('project.overview.threads')}>
      {#each [
        { id: 'all', label: copyOf(locale, 'all') },
        { id: 'active', label: copyOf(locale, 'active') },
        { id: 'shared', label: copyOf(locale, 'shared') },
        { id: 'private', label: copyOf(locale, 'myPrivate') },
        { id: 'archived', label: copyOf(locale, 'archived') }
      ] as tab (tab.id)}
        <button
          type="button"
          role="tab"
          aria-selected={threadFilter === tab.id}
          class="gh-tab"
          class:gh-tab--active={threadFilter === tab.id}
          data-testid={`project-thread-tab-${tab.id}`}
          onclick={() => (threadFilter = tab.id as ThreadFilter)}
        >
          {tab.label}
        </button>
      {/each}
    </div>

    {#if loading && threads.length === 0}
      <p class="gh-meta">{t('common.loading')}</p>
    {:else if filteredThreads.length === 0}
      <div class="gh-empty">{copyOf(locale, 'noMatchingThreads')}</div>
    {:else}
      <div class="gh-stack">
        {#each filteredThreads as th (th.id)}
          {@const isPrivate = th.visibility === ThreadVisibility.PRIVATE}
          <a class="gh-list-link" href={href(`/threads/${th.id}`)} data-testid="project-thread-row">
            <div class="gh-row gh-row--between">
              <div class="gh-row">
                {#if isPrivate}
                  <span class="gh-chip gh-chip--ai">
                    <Icon name="lock" size="sm" />
                    <span>{t('thread.visibility.private')}</span>
                  </span>
                {:else}
                  <span class="gh-chip">{t('thread.visibility.shared')}</span>
                {/if}
                <strong>{th.title || th.id}</strong>
              </div>
              {#if th.branch}
                <span class="gh-meta gh-mono">{th.branch}</span>
              {/if}
            </div>
          </a>
        {/each}
      </div>
    {/if}
  </section>

  <!-- Active branch locks -->
  <section class="gh-card" aria-labelledby="p04-locks-heading" data-testid="project-branch-locks">
    <h2 id="p04-locks-heading" class="gh-section-heading">
      <span class="gh-row">
        <Icon name="lock" size="sm" />
        <span>{copyOf(locale, 'branchLocks')}</span>
      </span>
    </h2>
    {#if derivedLocks.length === 0}
      <p class="gh-meta">{copyOf(locale, 'noBranchLocks')}</p>
    {:else}
      <div class="gh-stack">
        {#each derivedLocks as lk (lk.resource)}
          <div class="gh-row gh-row--between">
            <span class="gh-mono">{lk.resource}</span>
            <div class="gh-row">
              <span class="gh-chip {lk.state === 'waiting' ? 'gh-chip--warning' : 'gh-chip--info'}">
                {lk.holder}
              </span>
              {#if lk.threadId}
                <a class="gh-link gh-meta" href={href(`/threads/${lk.threadId}`)}>
                  {copyOf(locale, 'openThread')}
                </a>
              {/if}
            </div>
          </div>
        {/each}
      </div>
    {/if}
  </section>

  <!-- Recent builds & PRs -->
  <section class="gh-card" aria-labelledby="p04-builds-heading" data-testid="project-recent-builds">
    <div class="gh-section-heading">
      <span id="p04-builds-heading" class="gh-row">
        <Icon name="build-queue" size="sm" />
        <span>{copyOf(locale, 'recentBuildsAndPrs')}</span>
      </span>
      <a class="gh-link gh-meta" href={href('/runs')}>{t('page.p12.title')}</a>
    </div>

    {#if builds.length === 0}
      <p class="gh-meta">{copyOf(locale, 'noRecentBuilds')}</p>
    {:else}
      <div class="gh-stack">
        {#each builds as job (job.id)}
          {@const signLabel = formatSigningLabel(job.signedWith, locale)}
          <div class="gh-list-link">
            <div class="gh-row gh-row--between">
              <div class="gh-row">
                <strong>{job.title || job.id}</strong>
                <span class="gh-chip {jobChipClass(job.state)}">{JobState[job.state]}</span>
                <span class="gh-chip">{formatRouteLabel(job.route, locale)}</span>
                {#if signLabel}
                  <span class="gh-chip">{signLabel}</span>
                {/if}
              </div>
              {#if job.threadId}
                <a class="gh-link gh-meta" href={href(`/threads/${job.threadId}`)}>
                  {copyOf(locale, 'openThread')}
                </a>
              {/if}
            </div>
            {#if job.summary}
              <p class="gh-meta">{job.summary}</p>
            {/if}
          </div>
        {/each}
      </div>
    {/if}
  </section>
</section>

<style>
  .gh-stats-strip {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: var(--gh-space-s3);
  }

  @media (min-width: 640px) {
    .gh-stats-strip {
      grid-template-columns: repeat(4, minmax(0, 1fr));
    }
  }

  .gh-list-link {
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s1);
    padding: var(--gh-space-s3);
    border-radius: var(--gh-radius-card);
    border: 1px solid var(--gh-color-border-default);
    background: var(--gh-color-surface-secondary);
    text-decoration: none;
    color: var(--gh-color-text-primary);
  }

  .gh-list-link:hover {
    background: var(--gh-color-surface-hover);
  }
</style>
