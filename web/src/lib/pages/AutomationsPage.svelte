<script lang="ts">
  // P10 Automations — H5 read-only view (Level R) (Dev Plan §11.1, §14.1, §22 WP-309, R50).
  // - Lists automations: state (Draft / Testing / Awaiting approval / Active / Paused), owner,
  //   trigger summary, autonomy L0–L2, Unlimited budget label (when cap is null), last runs.
  // - Read-only desktop continuation banner ("Continue in the desktop app" / "请在桌面端继续").
  // - Zero mutation controls enabled.

  import { create } from '@bufbuild/protobuf';
  import { onMount } from 'svelte';
  import {
    AutomationService,
    AutomationServiceListRunsRequestSchema,
    AutomationState,
    ListAutomationsRequestSchema,
    type Automation,
    type AutomationRun
  } from '$lib/gen/guildhall/v1/automation_pb';
  import {
    ListProjectsRequestSchema,
    ProjectService,
    type Project
  } from '$lib/gen/guildhall/v1/project_pb';
  import { localeStore, tStore } from '$lib/l10n';
  import { parseGuildError } from '$lib/net';
  import { authStore, type AuthStore } from '$lib/state';
  import Icon from '$lib/components/Icon.svelte';
  import ReadOnlyDesktopBanner from './ReadOnlyDesktopBanner.svelte';
  import { copyOf } from './copy';
  import { p2p3CopyOf } from './copyP2P3';
  import { formatBudgetCap, formatDateTime } from './format';
  import { parseAutomationDefinition, summarizeTrigger } from './p2p3Helpers';
  import './styles.css';

  export interface AutomationsPageData {
    readonly automations: readonly Automation[];
    readonly recentRunsById?: Readonly<Record<string, readonly AutomationRun[]>>;
    readonly projects?: readonly Project[];
  }

  export interface AutomationsPageApi {
    listAutomations: () => Promise<readonly Automation[]>;
    listRuns?: (automationId: string) => Promise<readonly AutomationRun[]>;
    listProjects?: () => Promise<readonly Project[]>;
  }

  interface Props {
    auth?: AuthStore;
    initialData?: AutomationsPageData;
    api?: AutomationsPageApi;
    baseHref?: string;
  }

  let { auth = authStore, initialData, api, baseHref = '' }: Props = $props();

  let authState = $derived($auth);
  let locale = $derived($localeStore);
  let t = $derived($tStore);
  let clock24h = $derived(authState.me?.clock24h ?? true);

  type StateFilter = 'all' | 'active' | 'draft' | 'testing' | 'awaiting' | 'paused';

  let automations = $state<readonly Automation[]>([]);
  let recentRunsById = $state<Readonly<Record<string, readonly AutomationRun[]>>>({});
  let projects = $state<readonly Project[]>([]);
  let stateFilter = $state<StateFilter>('all');
  let projectFilter = $state('all');
  let searchQuery = $state('');
  let loading = $state(false);
  let errorText = $state('');

  $effect(() => {
    if (!initialData) return;
    automations = initialData.automations;
    recentRunsById = initialData.recentRunsById ?? {};
    projects = initialData.projects ?? [];
  });

  function href(path: string): string {
    return `${baseHref}${path}`;
  }

  async function loadAll(): Promise<void> {
    if (initialData && !api) return;
    loading = true;
    errorText = '';
    try {
      if (api) {
        const [list, projList] = await Promise.all([
          api.listAutomations(),
          api.listProjects ? api.listProjects().catch(() => []) : Promise.resolve([])
        ]);
        automations = list;
        projects = projList;
        if (api.listRuns) {
          const runEntries = await Promise.all(
            list.slice(0, 12).map(async (a) => [a.id, await api.listRuns!(a.id).catch(() => [])] as const)
          );
          recentRunsById = Object.fromEntries(runEntries);
        }
      } else {
        const autoSvc = auth.guildClient.service(AutomationService);
        const projSvc = auth.guildClient.service(ProjectService);
        const [autoRes, projRes] = await Promise.allSettled([
          autoSvc.listAutomations(create(ListAutomationsRequestSchema, {})),
          projSvc.listProjects(create(ListProjectsRequestSchema, {}))
        ]);
        if (autoRes.status === 'fulfilled') {
          automations = autoRes.value.automations;
          const runEntries = await Promise.all(
            automations.slice(0, 12).map(async (a) => {
              try {
                const r = await autoSvc.listRuns(
                  create(AutomationServiceListRunsRequestSchema, { automationId: a.id })
                );
                return [a.id, r.runs] as const;
              } catch {
                return [a.id, [] as readonly AutomationRun[]] as const;
              }
            })
          );
          recentRunsById = Object.fromEntries(runEntries);
        } else {
          errorText = parseGuildError(autoRes.reason).message;
        }
        if (projRes.status === 'fulfilled') {
          projects = projRes.value.projects;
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
      void loadAll();
    }
  });

  function effectiveDisplayState(auto: Automation): 'draft' | 'testing' | 'awaiting' | 'active' | 'paused' {
    if (auto.state === AutomationState.ACTIVE) return 'active';
    if (auto.state === AutomationState.PAUSED) return 'paused';
    if (auto.state === AutomationState.AWAITING_APPROVAL) return 'awaiting';
    const def = parseAutomationDefinition(auto.definitionJson);
    const runs = recentRunsById[auto.id] ?? [];
    if (def.testedVersion > 0 || runs.some((r) => r.test)) {
      return 'testing';
    }
    return 'draft';
  }

  function stateBadge(st: ReturnType<typeof effectiveDisplayState>): { label: string; cls: string } {
    switch (st) {
      case 'active':
        return { label: p2p3CopyOf(locale, 'automationsStateActive'), cls: 'gh-chip--success' };
      case 'testing':
        return { label: p2p3CopyOf(locale, 'automationsStateTesting'), cls: 'gh-chip--info' };
      case 'awaiting':
        return { label: p2p3CopyOf(locale, 'automationsStateAwaiting'), cls: 'gh-chip--warning' };
      case 'paused':
        return { label: p2p3CopyOf(locale, 'automationsStatePaused'), cls: 'gh-chip--critical' };
      default:
        return { label: p2p3CopyOf(locale, 'automationsStateDraft'), cls: '' };
    }
  }

  function autonomyLabel(level: string): string {
    const up = (level || 'L0').toUpperCase();
    if (up === 'L0') return t('automations.level.l0');
    if (up === 'L1') return t('automations.level.l1');
    if (up === 'L2') return t('automations.level.l2');
    if (up === 'L3') return t('automations.level.l3');
    return up;
  }

  let filteredAutomations = $derived.by(() => {
    const q = searchQuery.trim().toLowerCase();
    return automations.filter((a) => {
      if (projectFilter !== 'all' && a.projectId !== projectFilter) return false;
      const eff = effectiveDisplayState(a);
      if (stateFilter !== 'all' && eff !== stateFilter) return false;
      if (q) {
        const def = parseAutomationDefinition(a.definitionJson);
        const hay = [
          a.name,
          a.id,
          a.projectId,
          a.autonomy,
          a.owner?.name ?? '',
          a.owner?.memberId ?? '',
          ...def.triggers.map(summarizeTrigger)
        ]
          .join(' ')
          .toLowerCase();
        if (!hay.includes(q)) return false;
      }
      return true;
    });
  });
</script>

<section class="gh-page" aria-labelledby="p10-title" data-testid="page-p10-automations">
  <header class="gh-page-header">
    <div class="gh-page-title-group">
      <Icon name="automation" size="lg" />
      <div>
        <h1 id="p10-title" class="gh-page-title">{t('page.p10.title')}</h1>
        <p class="gh-page-subtitle">{p2p3CopyOf(locale, 'automationsSubtitle')}</p>
      </div>
    </div>
    <span class="gh-chip">{automations.length}</span>
  </header>

  <ReadOnlyDesktopBanner
    desktopUrl="guildhall://automations"
    hint={p2p3CopyOf(locale, 'desktopEditHint')}
  />

  <!-- Filter & search bar (pure client-side read-only view filters) -->
  <div class="gh-card">
    <div class="gh-grid gh-grid--2">
      <input
        type="search"
        class="gh-input"
        placeholder={p2p3CopyOf(locale, 'automationsSearchPlaceholder')}
        bind:value={searchQuery}
        aria-label={t('common.search')}
        data-testid="automations-search-input"
      />
      <select
        class="gh-select"
        bind:value={projectFilter}
        aria-label={t('thread.new.project')}
        data-testid="automations-project-filter"
      >
        <option value="all">{copyOf(locale, 'dailyLogAllProjects')}</option>
        {#each projects as p (p.id)}
          <option value={p.id}>{p.name}</option>
        {/each}
      </select>
    </div>

    <div class="gh-tabs" role="tablist">
      {#each ['all', 'active', 'testing', 'draft', 'awaiting', 'paused'] as st (st)}
        <button
          type="button"
          role="tab"
          aria-selected={stateFilter === st}
          class="gh-tab"
          class:gh-tab--active={stateFilter === st}
          onclick={() => (stateFilter = st as StateFilter)}
        >
          {st === 'all'
            ? p2p3CopyOf(locale, 'automationsStateAll')
            : st === 'active'
              ? p2p3CopyOf(locale, 'automationsStateActive')
              : st === 'testing'
                ? p2p3CopyOf(locale, 'automationsStateTesting')
                : st === 'awaiting'
                  ? p2p3CopyOf(locale, 'automationsStateAwaiting')
                  : st === 'paused'
                    ? p2p3CopyOf(locale, 'automationsStatePaused')
                    : p2p3CopyOf(locale, 'automationsStateDraft')}
        </button>
      {/each}
    </div>
  </div>

  {#if errorText}
    <div class="gh-card gh-card--critical" role="alert">{errorText}</div>
  {/if}

  {#if loading && automations.length === 0}
    <div class="gh-empty">{t('common.loading')}</div>
  {:else if filteredAutomations.length === 0}
    <div class="gh-empty">{t('automations.empty')}</div>
  {:else}
    <div class="gh-stack">
      {#each filteredAutomations as auto (auto.id)}
        {@const def = parseAutomationDefinition(auto.definitionJson)}
        {@const effState = effectiveDisplayState(auto)}
        {@const badge = stateBadge(effState)}
        {@const runs = recentRunsById[auto.id] ?? []}
        {@const latestRun = runs[0] ?? null}
        <article class="gh-card" data-testid="automation-card">
          <div class="gh-row gh-row--between">
            <div class="gh-row">
              <a class="gh-link" href={href(`/automations/${auto.id}`)}>
                <strong>{auto.name || auto.id}</strong>
              </a>
              <span class="gh-chip {badge.cls}" data-testid="automation-state-chip">
                {badge.label}
              </span>
              <span class="gh-chip gh-chip--ai" data-testid="automation-autonomy-chip">
                {autonomyLabel(auto.autonomy)}
              </span>
              <span class="gh-meta gh-mono">v{auto.version}</span>
            </div>

            <a
              class="gh-btn gh-btn--sm"
              href={href(`/automations/${auto.id}`)}
              data-testid="automation-inspect-link"
            >
              {p2p3CopyOf(locale, 'automationsInspectBuilder')}
            </a>
          </div>

          {#if def.description}
            <p class="gh-meta gh-auto-para">{def.description}</p>
          {/if}

          <div class="gh-row">
            <span class="gh-meta">
              {p2p3CopyOf(locale, 'automationsOwnerLabel')}:
              <strong>{auto.owner?.name || auto.owner?.memberId || '—'}</strong>
            </span>
            {#if auto.projectId}
              <a class="gh-chip gh-link" href={href(`/projects/${auto.projectId}`)}>
                {auto.projectId}
              </a>
            {/if}
            <span class="gh-chip" data-testid="automation-budget-chip">
              {p2p3CopyOf(locale, 'automationsBudgetLabel')}:
              {formatBudgetCap(auto.budgetCapMicro, locale)}
            </span>
          </div>

          <div class="gh-row">
            <span class="gh-meta">{p2p3CopyOf(locale, 'automationsTriggerLabel')}:</span>
            {#if def.triggers.length === 0}
              <span class="gh-chip">manual</span>
            {:else}
              {#each def.triggers as trig, ti (ti)}
                <span class="gh-chip gh-mono">{summarizeTrigger(trig)}</span>
              {/each}
            {/if}
          </div>

          <div class="gh-row gh-row--between">
            <span class="gh-meta">
              {p2p3CopyOf(locale, 'automationsLastRunLabel')}:
              {#if auto.lastRunAt !== undefined && Number(auto.lastRunAt) > 0}
                {formatDateTime(auto.lastRunAt, locale, clock24h)}
              {:else}
                {p2p3CopyOf(locale, 'automationsNoRunsYet')}
              {/if}
            </span>

            {#if latestRun}
              <div class="gh-row" data-testid="automation-last-run-chip">
                {#if latestRun.test}
                  <span class="gh-chip gh-chip--info">
                    {p2p3CopyOf(locale, 'builderTestRunBadge')}
                  </span>
                {/if}
                <span
                  class="gh-chip {latestRun.state === 'failed' ? 'gh-chip--critical' : latestRun.state === 'completed' ? 'gh-chip--success' : 'gh-chip--info'}"
                >
                  {latestRun.state}
                </span>
                {#if latestRun.summary}
                  <span class="gh-meta">{latestRun.summary}</span>
                {/if}
              </div>
            {/if}
          </div>
        </article>
      {/each}
    </div>
  {/if}
</section>

<style>
  .gh-auto-para {
    margin: 0;
  }
</style>
