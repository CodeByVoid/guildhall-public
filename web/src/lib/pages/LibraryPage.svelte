<script lang="ts">
  // P13 Library — H5 read-only view (Level R) (Dev Plan §11.1, §14.1, §22 WP-309; P12 prompt stats).
  // - Read-only template catalog: prompt & workflow templates, tags, search
  // - P12 prompt statistics summary (reuse count, success rate, recent shared threads; D2 excluded)
  // - Read-only agent profiles & skills directory
  // - Desktop continuation banner ("Continue in the desktop app" / "请在桌面端继续"); zero mutations

  import { create } from '@bufbuild/protobuf';
  import { onMount } from 'svelte';
  import {
    AutomationService,
    ListTemplatesRequestSchema,
    type AutomationTemplate
  } from '$lib/gen/guildhall/v1/automation_pb';
  import {
    GetPromptStatsRequestSchema,
    LibraryService,
    ListAgentsRequestSchema,
    ListPromptsRequestSchema,
    ListSkillsRequestSchema,
    type AgentProfile,
    type GetPromptStatsResponse,
    type PromptItem,
    type Skill
  } from '$lib/gen/guildhall/v1/library_pb';
  import { localeStore, tStore } from '$lib/l10n';
  import { parseGuildError } from '$lib/net';
  import { authStore, type AuthStore } from '$lib/state';
  import Icon from '$lib/components/Icon.svelte';
  import ReadOnlyDesktopBanner from './ReadOnlyDesktopBanner.svelte';
  import { p2p3CopyOf } from './copyP2P3';
  import { parseAutomationDefinition, parseLibraryPromptItem } from './p2p3Helpers';
  import './styles.css';

  export interface LibraryPageData {
    readonly prompts: readonly PromptItem[];
    readonly workflowTemplates?: readonly AutomationTemplate[];
    readonly agents?: readonly AgentProfile[];
    readonly skills?: readonly Skill[];
    readonly promptStatsById?: Readonly<Record<string, GetPromptStatsResponse>>;
  }

  export interface LibraryPageApi {
    loadLibrary: (query?: string) => Promise<LibraryPageData>;
    getPromptStats?: (promptItemId: string) => Promise<GetPromptStatsResponse>;
  }

  interface Props {
    initialQuery?: string;
    auth?: AuthStore;
    initialData?: LibraryPageData;
    api?: LibraryPageApi;
    baseHref?: string;
  }

  let { initialQuery = '', auth = authStore, initialData, api, baseHref = '' }: Props = $props();

  let locale = $derived($localeStore);
  let t = $derived($tStore);

  type LibraryTab = 'all' | 'prompts' | 'workflows' | 'agents';

  let prompts = $state<readonly PromptItem[]>([]);
  let workflowTemplates = $state<readonly AutomationTemplate[]>([]);
  let agents = $state<readonly AgentProfile[]>([]);
  let skills = $state<readonly Skill[]>([]);
  let promptStatsById = $state<Record<string, GetPromptStatsResponse>>({});

  let activeTab = $state<LibraryTab>('all');
  let searchQuery = $state('');
  let selectedTag = $state('all');
  let expandedPromptId = $state('');
  let loading = $state(false);
  let errorText = $state('');

  $effect(() => {
    if (initialData) {
      prompts = initialData.prompts;
      workflowTemplates = initialData.workflowTemplates ?? [];
      agents = initialData.agents ?? [];
      skills = initialData.skills ?? [];
      promptStatsById = { ...(initialData.promptStatsById ?? {}) };
      if (initialQuery) searchQuery = initialQuery;
      return;
    }
    if (initialQuery) {
      searchQuery = initialQuery;
    }
  });

  function href(path: string): string {
    return `${baseHref}${path}`;
  }

  async function loadLibrary(): Promise<void> {
    if (initialData && !api) return;
    loading = true;
    errorText = '';
    try {
      if (api) {
        const res = await api.loadLibrary(searchQuery);
        prompts = res.prompts;
        workflowTemplates = res.workflowTemplates ?? [];
        agents = res.agents ?? [];
        skills = res.skills ?? [];
        promptStatsById = { ...(res.promptStatsById ?? {}) };
      } else {
        const libSvc = auth.guildClient.service(LibraryService);
        const autoSvc = auth.guildClient.service(AutomationService);
        const [pRes, wRes, aRes, sRes] = await Promise.allSettled([
          libSvc.listPrompts(create(ListPromptsRequestSchema, { query: searchQuery })),
          autoSvc.listTemplates(create(ListTemplatesRequestSchema, {})),
          libSvc.listAgents(create(ListAgentsRequestSchema, {})),
          libSvc.listSkills(create(ListSkillsRequestSchema, {}))
        ]);
        if (pRes.status === 'fulfilled') prompts = pRes.value.prompts;
        else errorText = parseGuildError(pRes.reason).message;
        if (wRes.status === 'fulfilled') workflowTemplates = wRes.value.templates;
        if (aRes.status === 'fulfilled') agents = aRes.value.agents;
        if (sRes.status === 'fulfilled') skills = sRes.value.skills;
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      loading = false;
    }
  }

  async function togglePromptStats(promptItemId: string): Promise<void> {
    if (expandedPromptId === promptItemId) {
      expandedPromptId = '';
      return;
    }
    expandedPromptId = promptItemId;
    if (promptStatsById[promptItemId]) return;
    try {
      if (api?.getPromptStats) {
        const st = await api.getPromptStats(promptItemId);
        promptStatsById = { ...promptStatsById, [promptItemId]: st };
      } else if (!initialData) {
        const libSvc = auth.guildClient.service(LibraryService);
        const st = await libSvc.getPromptStats(
          create(GetPromptStatsRequestSchema, { promptItemId })
        );
        promptStatsById = { ...promptStatsById, [promptItemId]: st };
      }
    } catch {
      // Keep inline computed reuse/success figures if RPC fails.
    }
  }

  onMount(() => {
    if (!initialData) {
      void loadLibrary();
    }
  });

  let parsedPrompts = $derived(prompts.map(parseLibraryPromptItem));

  let allTags = $derived.by(() => {
    const tagSet = new Set<string>();
    for (const p of parsedPrompts) {
      for (const tg of p.tags) tagSet.add(tg);
    }
    for (const wf of workflowTemplates) {
      const def = parseAutomationDefinition(wf.definitionJson);
      for (const tg of def.tags) tagSet.add(tg);
    }
    return [...tagSet].sort();
  });

  let filteredPrompts = $derived.by(() => {
    const q = searchQuery.trim().toLowerCase();
    return parsedPrompts.filter((p) => {
      if (selectedTag !== 'all' && !p.tags.includes(selectedTag)) return false;
      if (!q) return true;
      return (
        p.name.toLowerCase().includes(q) ||
        p.body.toLowerCase().includes(q) ||
        p.description.toLowerCase().includes(q) ||
        p.tags.some((tg) => tg.toLowerCase().includes(q))
      );
    });
  });

  let filteredWorkflows = $derived.by(() => {
    const q = searchQuery.trim().toLowerCase();
    return workflowTemplates
      .map((wf) => ({ wf, def: parseAutomationDefinition(wf.definitionJson) }))
      .filter(({ wf, def }) => {
        if (selectedTag !== 'all' && !def.tags.includes(selectedTag)) return false;
        if (!q) return true;
        return (
          wf.nameKey.toLowerCase().includes(q) ||
          wf.descriptionKey.toLowerCase().includes(q) ||
          def.description.toLowerCase().includes(q) ||
          def.tags.some((tg) => tg.toLowerCase().includes(q))
        );
      });
  });

  // P12 prompt statistics summary aggregates
  let totalReuses = $derived(parsedPrompts.reduce((acc, p) => acc + p.reuseCount, 0));
  let totalSuccesses = $derived(parsedPrompts.reduce((acc, p) => acc + p.successCount, 0));
  let avgSuccessRatePct = $derived(
    totalReuses > 0 ? Math.round((totalSuccesses / totalReuses) * 100) : null
  );
  let topPrompt = $derived.by(() => {
    if (parsedPrompts.length === 0) return null;
    return [...parsedPrompts].sort((a, b) => b.reuseCount - a.reuseCount)[0];
  });
</script>

<section class="gh-page" aria-labelledby="p13-title" data-testid="page-p13-library">
  <header class="gh-page-header">
    <div class="gh-page-title-group">
      <Icon name="library" size="lg" />
      <div>
        <h1 id="p13-title" class="gh-page-title">{t('page.p13.title')}</h1>
        <p class="gh-page-subtitle">{p2p3CopyOf(locale, 'librarySubtitle')}</p>
      </div>
    </div>
    <span class="gh-chip">{p2p3CopyOf(locale, 'privateThreadExcludedBadge')}</span>
  </header>

  <ReadOnlyDesktopBanner
    desktopUrl="guildhall://library"
    hint={p2p3CopyOf(locale, 'desktopEditHint')}
  />

  <!-- P12 Prompt statistics summary -->
  <section class="gh-card gh-card--info" aria-labelledby="p13-stats-heading" data-testid="p12-prompt-stats-summary">
    <h2 id="p13-stats-heading" class="gh-section-heading">
      {p2p3CopyOf(locale, 'libraryP12StatsTitle')}
    </h2>
    <div class="gh-grid gh-grid--auto">
      <div class="gh-card">
        <span class="gh-meta">{p2p3CopyOf(locale, 'libraryP12TotalItems')}</span>
        <strong>{parsedPrompts.length + workflowTemplates.length}</strong>
      </div>
      <div class="gh-card">
        <span class="gh-meta">{p2p3CopyOf(locale, 'libraryP12TotalReuses')}</span>
        <strong data-testid="p12-total-reuses">{totalReuses}</strong>
      </div>
      <div class="gh-card">
        <span class="gh-meta">{p2p3CopyOf(locale, 'libraryP12AvgSuccess')}</span>
        <strong data-testid="p12-avg-success">
          {avgSuccessRatePct !== null ? `${avgSuccessRatePct}%` : '—'}
        </strong>
      </div>
      {#if topPrompt}
        <div class="gh-card">
          <span class="gh-meta">{p2p3CopyOf(locale, 'libraryP12TopPrompt')}</span>
          <strong>{topPrompt.name}</strong>
          <span class="gh-meta">
            {p2p3CopyOf(locale, 'libraryReuseCount')}: {topPrompt.reuseCount}
          </span>
        </div>
      {/if}
    </div>
  </section>

  <!-- Search, tag filter, and category tabs -->
  <div class="gh-card">
    <input
      type="search"
      class="gh-input"
      placeholder={p2p3CopyOf(locale, 'librarySearchPlaceholder')}
      bind:value={searchQuery}
      aria-label={t('common.search')}
      data-testid="library-search-input"
    />

    {#if allTags.length > 0}
      <div class="gh-row" data-testid="library-tag-filters">
        <button
          type="button"
          class="gh-chip {selectedTag === 'all' ? 'gh-chip--brand' : ''}"
          onclick={() => (selectedTag = 'all')}
        >
          {p2p3CopyOf(locale, 'libraryAllTags')}
        </button>
        {#each allTags as tg (tg)}
          <button
            type="button"
            class="gh-chip {selectedTag === tg ? 'gh-chip--brand' : ''}"
            onclick={() => (selectedTag = tg)}
            data-testid={`library-tag-${tg}`}
          >
            #{tg}
          </button>
        {/each}
      </div>
    {/if}

    <div class="gh-tabs" role="tablist">
      {#each ['all', 'prompts', 'workflows', 'agents'] as tab (tab)}
        <button
          type="button"
          role="tab"
          aria-selected={activeTab === tab}
          class="gh-tab"
          class:gh-tab--active={activeTab === tab}
          onclick={() => (activeTab = tab as LibraryTab)}
        >
          {tab === 'all'
            ? p2p3CopyOf(locale, 'libraryTabAll')
            : tab === 'prompts'
              ? p2p3CopyOf(locale, 'libraryTabPrompts')
              : tab === 'workflows'
                ? p2p3CopyOf(locale, 'libraryTabWorkflows')
                : p2p3CopyOf(locale, 'libraryTabAgentsSkills')}
        </button>
      {/each}
    </div>
  </div>

  {#if errorText}
    <div class="gh-card gh-card--critical" role="alert">{errorText}</div>
  {/if}

  {#if loading && parsedPrompts.length === 0 && workflowTemplates.length === 0}
    <div class="gh-empty">{t('common.loading')}</div>
  {:else}
    <!-- Prompt templates -->
    {#if activeTab === 'all' || activeTab === 'prompts'}
      <section class="gh-stack" data-testid="library-prompts-section">
        <h2 class="gh-section-heading">{t('library.prompts')} ({filteredPrompts.length})</h2>
        {#if filteredPrompts.length === 0}
          <div class="gh-empty">{t('library.empty')}</div>
        {:else}
          {#each filteredPrompts as item (item.id)}
            {@const stats = promptStatsById[item.id]}
            {@const ratePct = Math.round(
              (stats ? stats.successRate : item.successRate) * 100
            )}
            <article class="gh-card" data-testid="library-prompt-card">
              <div class="gh-row gh-row--between">
                <div class="gh-row">
                  <strong>{item.name}</strong>
                  <span class="gh-chip gh-chip--ai">{item.kind}</span>
                  <span class="gh-meta gh-mono">v{item.version}</span>
                </div>
                <button
                  type="button"
                  class="gh-btn gh-btn--sm"
                  onclick={() => togglePromptStats(item.id)}
                  data-testid="library-prompt-stats-btn"
                >
                  {expandedPromptId === item.id
                    ? p2p3CopyOf(locale, 'libraryHideStats')
                    : p2p3CopyOf(locale, 'libraryInspectStats')}
                </button>
              </div>

              {#if item.description}
                <p class="gh-meta gh-lib-para">{item.description}</p>
              {/if}

              <p class="gh-lib-body">{item.body}</p>

              <div class="gh-row">
                <span class="gh-chip">
                  {p2p3CopyOf(locale, 'libraryReuseCount')}: {item.reuseCount}
                </span>
                <span class="gh-chip gh-chip--success">
                  {p2p3CopyOf(locale, 'librarySuccessRate')}: {item.reuseCount > 0 ? `${ratePct}%` : '—'}
                </span>
                <span class="gh-chip">
                  {p2p3CopyOf(locale, 'libraryStars')}: {item.stars}
                </span>
                {#each item.tags as tg (tg)}
                  <span class="gh-chip gh-chip--brand">#{tg}</span>
                {/each}
              </div>

              {#if item.variables.length > 0}
                <div class="gh-row">
                  <span class="gh-meta">{p2p3CopyOf(locale, 'libraryVariables')}:</span>
                  {#each item.variables as v (v)}
                    <span class="gh-chip gh-mono">{`{{${v}}}`}</span>
                  {/each}
                </div>
              {/if}

              {#if expandedPromptId === item.id && stats}
                <div class="gh-card gh-card--tinted" data-testid="library-prompt-stats-detail">
                  <div class="gh-row">
                    <span class="gh-meta">{p2p3CopyOf(locale, 'libraryRecentThreads')}:</span>
                    {#if stats.recentThreadIds.length === 0}
                      <span class="gh-meta">—</span>
                    {:else}
                      {#each stats.recentThreadIds as tid (tid)}
                        <a class="gh-chip gh-link" href={href(`/threads/${tid}`)}>{tid}</a>
                      {/each}
                    {/if}
                  </div>
                </div>
              {/if}
            </article>
          {/each}
        {/if}
      </section>
    {/if}

    <!-- Workflow templates -->
    {#if activeTab === 'all' || activeTab === 'workflows'}
      <section class="gh-stack" data-testid="library-workflows-section">
        <h2 class="gh-section-heading">
          {p2p3CopyOf(locale, 'libraryTabWorkflows')} ({filteredWorkflows.length})
        </h2>
        {#if filteredWorkflows.length === 0}
          <div class="gh-empty">{t('library.empty')}</div>
        {:else}
          <div class="gh-grid gh-grid--2">
            {#each filteredWorkflows as { wf, def } (wf.id)}
              <article class="gh-card" data-testid="library-workflow-card">
                <div class="gh-row gh-row--between">
                  <strong>{wf.nameKey}</strong>
                  <span class="gh-chip gh-chip--info">
                    {def.steps.length} {p2p3CopyOf(locale, 'libraryStepsCount')}
                  </span>
                </div>
                <p class="gh-meta gh-lib-para">{def.description || wf.descriptionKey}</p>
                {#if def.tags.length > 0}
                  <div class="gh-row">
                    {#each def.tags as tg (tg)}
                      <span class="gh-chip">#{tg}</span>
                    {/each}
                  </div>
                {/if}
              </article>
            {/each}
          </div>
        {/if}
      </section>
    {/if}

    <!-- Agents & skills -->
    {#if activeTab === 'all' || activeTab === 'agents'}
      {#if agents.length > 0 || skills.length > 0 || activeTab === 'agents'}
        <div class="gh-grid gh-grid--2" data-testid="library-agents-skills-section">
          <section class="gh-card">
            <h2 class="gh-section-heading">{p2p3CopyOf(locale, 'libraryAgentsTitle')}</h2>
            {#if agents.length === 0}
              <p class="gh-meta gh-lib-para">{t('library.empty')}</p>
            {:else}
              <div class="gh-stack">
                {#each agents as ag (ag.id)}
                  <div class="gh-lib-row">
                    <div class="gh-row gh-row--between">
                      <strong>{ag.name}</strong>
                      <span class="gh-chip {ag.available ? 'gh-chip--success' : ''}">
                        {ag.available
                          ? p2p3CopyOf(locale, 'libraryAvailable')
                          : p2p3CopyOf(locale, 'libraryUnavailable')}
                      </span>
                    </div>
                    <div class="gh-row">
                      <span class="gh-chip gh-mono">{ag.backend}</span>
                      <span class="gh-chip">{ag.role}</span>
                    </div>
                    {#if ag.description}
                      <p class="gh-meta gh-lib-para">{ag.description}</p>
                    {/if}
                  </div>
                {/each}
              </div>
            {/if}
          </section>

          <section class="gh-card">
            <h2 class="gh-section-heading">{p2p3CopyOf(locale, 'librarySkillsTitle')}</h2>
            {#if skills.length === 0}
              <p class="gh-meta gh-lib-para">{t('library.empty')}</p>
            {:else}
              <div class="gh-stack">
                {#each skills as sk (sk.id)}
                  <div class="gh-lib-row">
                    <div class="gh-row gh-row--between">
                      <strong>{sk.name}</strong>
                      {#if sk.source}
                        <span class="gh-chip gh-mono">{sk.source}</span>
                      {/if}
                    </div>
                    {#if sk.description}
                      <p class="gh-meta gh-lib-para">{sk.description}</p>
                    {/if}
                  </div>
                {/each}
              </div>
            {/if}
          </section>
        </div>
      {/if}
    {/if}
  {/if}
</section>

<style>
  .gh-lib-para {
    margin: 0;
  }

  .gh-lib-body {
    margin: 0;
    padding: var(--gh-space-s2);
    border-radius: var(--gh-radius-button);
    background: var(--gh-color-surface-secondary);
    font-size: var(--gh-type-body-compact-size);
    line-height: var(--gh-type-body-compact-line-height);
    white-space: pre-wrap;
  }

  .gh-lib-row {
    padding: var(--gh-space-s2) var(--gh-space-s3);
    border-radius: var(--gh-radius-button);
    border: 1px solid var(--gh-color-border-default);
    background: var(--gh-color-surface-primary);
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s1);
  }
</style>
