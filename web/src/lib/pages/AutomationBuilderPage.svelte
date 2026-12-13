<script lang="ts">
  // P11 Automation builder — H5 read-only view (Level R) (Dev Plan §11.1, §14.1, §22 WP-309, R50).
  // - Read-only step pipeline, trigger configuration, policy summary, recent runs
  // - Optional Published vs Unpublished draft viewer (read-only switch)
  // - Desktop continuation banner ("Continue in the desktop app" / "请在桌面端继续")
  // - Zero mutation controls enabled.

  import { create } from '@bufbuild/protobuf';
  import { onMount } from 'svelte';
  import {
    AutomationService,
    AutomationServiceListRunsRequestSchema,
    AutomationState,
    GetAutomationRequestSchema,
    type Automation,
    type AutomationRun
  } from '$lib/gen/guildhall/v1/automation_pb';
  import { localeStore, tStore } from '$lib/l10n';
  import { parseGuildError } from '$lib/net';
  import { authStore, type AuthStore } from '$lib/state';
  import Icon from '$lib/components/Icon.svelte';
  import ReadOnlyDesktopBanner from './ReadOnlyDesktopBanner.svelte';
  import { p2p3CopyOf } from './copyP2P3';
  import { formatBudgetCap, formatDateTime, formatDurationMs } from './format';
  import { parseAutomationDefinition, summarizeTrigger } from './p2p3Helpers';
  import './styles.css';

  export interface AutomationBuilderPageData {
    readonly automation: Automation | null;
    readonly draft?: Automation | null;
    readonly runs: readonly AutomationRun[];
  }

  export interface AutomationBuilderPageApi {
    getAutomation: (id: string) => Promise<{ automation: Automation | null; draft: Automation | null }>;
    listRuns: (id: string) => Promise<readonly AutomationRun[]>;
  }

  interface Props {
    automationId: string;
    auth?: AuthStore;
    initialData?: AutomationBuilderPageData;
    api?: AutomationBuilderPageApi;
    baseHref?: string;
  }

  let { automationId, auth = authStore, initialData, api, baseHref = '' }: Props = $props();

  let authState = $derived($auth);
  let locale = $derived($localeStore);
  let t = $derived($tStore);
  let clock24h = $derived(authState.me?.clock24h ?? true);

  let automation = $state<Automation | null>(null);
  let draft = $state<Automation | null>(null);
  let runs = $state<readonly AutomationRun[]>([]);
  let viewMode = $state<'published' | 'draft'>('published');
  let loading = $state(false);
  let errorText = $state('');

  $effect(() => {
    if (!initialData) return;
    automation = initialData.automation;
    draft = initialData.draft ?? null;
    runs = initialData.runs;
  });

  function href(path: string): string {
    return `${baseHref}${path}`;
  }

  async function loadBuilder(): Promise<void> {
    if (initialData && !api) return;
    if (!automationId) return;
    loading = true;
    errorText = '';
    try {
      if (api) {
        const [aRes, rRes] = await Promise.all([
          api.getAutomation(automationId),
          api.listRuns(automationId)
        ]);
        automation = aRes.automation;
        draft = aRes.draft;
        runs = rRes;
      } else {
        const autoSvc = auth.guildClient.service(AutomationService);
        const [aRes, rRes] = await Promise.all([
          autoSvc.getAutomation(create(GetAutomationRequestSchema, { id: automationId })),
          autoSvc.listRuns(create(AutomationServiceListRunsRequestSchema, { automationId }))
        ]);
        automation = aRes.automation ?? null;
        draft = aRes.draft ?? null;
        runs = rRes.runs;
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      loading = false;
    }
  }

  onMount(() => {
    if (!initialData) {
      void loadBuilder();
    }
  });

  let activeTarget = $derived(viewMode === 'draft' && draft ? draft : automation);
  let definition = $derived(parseAutomationDefinition(activeTarget?.definitionJson));

  function autonomyLabel(level: string | undefined): string {
    const up = (level || 'L0').toUpperCase();
    if (up === 'L0') return t('automations.level.l0');
    if (up === 'L1') return t('automations.level.l1');
    if (up === 'L2') return t('automations.level.l2');
    if (up === 'L3') return t('automations.level.l3');
    return up;
  }

  function stateLabel(st: AutomationState | undefined): string {
    if (st === AutomationState.ACTIVE) return p2p3CopyOf(locale, 'automationsStateActive');
    if (st === AutomationState.PAUSED) return p2p3CopyOf(locale, 'automationsStatePaused');
    if (st === AutomationState.AWAITING_APPROVAL) return p2p3CopyOf(locale, 'automationsStateAwaiting');
    if (definition.testedVersion > 0 || runs.some((r) => r.test)) {
      return p2p3CopyOf(locale, 'automationsStateTesting');
    }
    return p2p3CopyOf(locale, 'automationsStateDraft');
  }

  function stepKindLabel(kind: string): string {
    switch (kind) {
      case 'build':
        return p2p3CopyOf(locale, 'builderStepKindBuild');
      case 'side_effect':
        return p2p3CopyOf(locale, 'builderStepKindSideEffect');
      case 'meeting_notes':
        return p2p3CopyOf(locale, 'builderStepKindMeetingNotes');
      default:
        return p2p3CopyOf(locale, 'builderStepKindHermes');
    }
  }
</script>

<section class="gh-page" aria-labelledby="p11-title" data-testid="page-p11-automation-builder">
  <div class="gh-row">
    <a class="gh-link gh-meta" href={href('/automations')}>
      ← {p2p3CopyOf(locale, 'builderBackToList')}
    </a>
  </div>

  <header class="gh-page-header">
    <div class="gh-page-title-group">
      <Icon name="automation" size="lg" />
      <div>
        <h1 id="p11-title" class="gh-page-title">
          {activeTarget?.name || t('page.p11.title')}
        </h1>
        <p class="gh-page-subtitle">{p2p3CopyOf(locale, 'builderSubtitle')}</p>
      </div>
    </div>

    {#if activeTarget}
      <div class="gh-row">
        <span class="gh-chip gh-chip--info" data-testid="builder-state-chip">
          {stateLabel(activeTarget.state)}
        </span>
        <span class="gh-meta gh-mono">v{activeTarget.version}</span>
        {#if draft}
          <span class="gh-chip gh-chip--warning">{p2p3CopyOf(locale, 'builderDraftBadge')}</span>
        {/if}
      </div>
    {/if}
  </header>

  <ReadOnlyDesktopBanner
    desktopUrl={`guildhall://automations/${encodeURIComponent(automationId)}`}
    hint={p2p3CopyOf(locale, 'desktopEditHint')}
  />

  {#if errorText}
    <div class="gh-card gh-card--critical" role="alert">{errorText}</div>
  {/if}

  {#if loading && !activeTarget}
    <div class="gh-empty">{t('common.loading')}</div>
  {:else if !activeTarget}
    <div class="gh-empty">{t('automations.empty')}</div>
  {:else}
    {#if draft}
      <div class="gh-tabs" role="tablist">
        <button
          type="button"
          role="tab"
          aria-selected={viewMode === 'published'}
          class="gh-tab"
          class:gh-tab--active={viewMode === 'published'}
          onclick={() => (viewMode = 'published')}
        >
          {p2p3CopyOf(locale, 'builderViewPublished')}
        </button>
        <button
          type="button"
          role="tab"
          aria-selected={viewMode === 'draft'}
          class="gh-tab"
          class:gh-tab--active={viewMode === 'draft'}
          onclick={() => (viewMode = 'draft')}
        >
          {p2p3CopyOf(locale, 'builderViewDraft')}
        </button>
      </div>
    {/if}

    <!-- Policy & ownership summary -->
    <section class="gh-card" aria-labelledby="p11-policy-heading" data-testid="builder-policy-summary">
      <h2 id="p11-policy-heading" class="gh-section-heading">
        {p2p3CopyOf(locale, 'builderPolicySummary')}
      </h2>
      <div class="gh-grid gh-grid--auto">
        <div class="gh-card gh-card--tinted">
          <span class="gh-meta">{p2p3CopyOf(locale, 'automationsAutonomyLabel')}</span>
          <strong data-testid="builder-autonomy">{autonomyLabel(activeTarget.autonomy)}</strong>
        </div>
        <div class="gh-card gh-card--tinted">
          <span class="gh-meta">{p2p3CopyOf(locale, 'automationsOwnerLabel')}</span>
          <strong>{activeTarget.owner?.name || activeTarget.owner?.memberId || '—'}</strong>
        </div>
        <div class="gh-card gh-card--tinted">
          <span class="gh-meta">{p2p3CopyOf(locale, 'automationsBudgetLabel')}</span>
          <strong data-testid="builder-budget">
            {formatBudgetCap(activeTarget.budgetCapMicro, locale)}
          </strong>
        </div>
        <div class="gh-card gh-card--tinted">
          <span class="gh-meta">{p2p3CopyOf(locale, 'automationsNextRunLabel')}</span>
          <strong>
            {activeTarget.nextRunAt !== undefined && Number(activeTarget.nextRunAt) > 0
              ? formatDateTime(activeTarget.nextRunAt, locale, clock24h)
              : '—'}
          </strong>
        </div>
      </div>

      {#if definition.tags.length > 0}
        <div class="gh-row">
          <span class="gh-meta">{p2p3CopyOf(locale, 'builderTagsTitle')}:</span>
          {#each definition.tags as tag (tag)}
            <span class="gh-chip">#{tag}</span>
          {/each}
        </div>
      {/if}
    </section>

    <!-- Trigger configuration -->
    <section class="gh-card" aria-labelledby="p11-triggers-heading" data-testid="builder-triggers">
      <h2 id="p11-triggers-heading" class="gh-section-heading">
        {p2p3CopyOf(locale, 'builderTriggersTitle')}
      </h2>
      {#if definition.triggers.length === 0}
        <p class="gh-meta gh-builder-para">{p2p3CopyOf(locale, 'builderNoTriggers')}</p>
      {:else}
        <div class="gh-stack">
          {#each definition.triggers as trig, idx (idx)}
            <div class="gh-builder-row" data-testid="builder-trigger-row">
              <div class="gh-row gh-row--between">
                <strong class="gh-mono">{summarizeTrigger(trig)}</strong>
                {#if trig.timezone}
                  <span class="gh-chip">{trig.timezone}</span>
                {/if}
              </div>
              {#if trig.repositoryId || trig.branch}
                <div class="gh-row">
                  {#if trig.repositoryId}
                    <span class="gh-meta gh-mono">repo: {trig.repositoryId}</span>
                  {/if}
                  {#if trig.branch}
                    <span class="gh-meta gh-mono">branch: {trig.branch}</span>
                  {/if}
                </div>
              {/if}
            </div>
          {/each}
        </div>
      {/if}
    </section>

    <!-- Step pipeline -->
    <section class="gh-card" aria-labelledby="p11-pipeline-heading" data-testid="builder-step-pipeline">
      <h2 id="p11-pipeline-heading" class="gh-section-heading">
        {p2p3CopyOf(locale, 'builderPipelineTitle')} ({definition.steps.length})
      </h2>

      {#if definition.steps.length === 0}
        <p class="gh-meta gh-builder-para">{p2p3CopyOf(locale, 'builderNoSteps')}</p>
      {:else}
        <ol class="gh-step-list">
          {#each definition.steps as step, idx (step.id)}
            <li class="gh-builder-row" data-testid="builder-step-item">
              <div class="gh-row gh-row--between">
                <div class="gh-row">
                  <span class="gh-chip gh-chip--brand">{idx + 1}</span>
                  <strong>{step.name}</strong>
                  <span class="gh-chip gh-chip--ai">{stepKindLabel(step.kind)}</span>
                </div>
                {#if step.profile}
                  <span class="gh-chip">{step.profile}</span>
                {/if}
              </div>

              {#if step.prompt}
                <p class="gh-builder-code gh-mono">{step.prompt}</p>
              {/if}
              {#if step.cmd}
                <p class="gh-builder-code gh-mono">
                  {step.buildKind ? `[${step.buildKind}] ` : ''}{step.cmd}
                </p>
              {/if}
              {#if step.effectKind}
                <div class="gh-row">
                  <span class="gh-chip gh-chip--warning">{step.effectKind}</span>
                  {#if step.effectTarget}
                    <span class="gh-meta gh-mono">{step.effectTarget}</span>
                  {/if}
                </div>
              {/if}
              {#if step.skills && step.skills.length > 0}
                <div class="gh-row">
                  {#each step.skills as sk (sk)}
                    <span class="gh-chip">{sk}</span>
                  {/each}
                </div>
              {/if}
            </li>
          {/each}
        </ol>
      {/if}
    </section>

    <!-- Recent runs -->
    <section class="gh-card" aria-labelledby="p11-runs-heading" data-testid="builder-recent-runs">
      <h2 id="p11-runs-heading" class="gh-section-heading">
        {p2p3CopyOf(locale, 'builderRecentRunsTitle')}
      </h2>

      {#if runs.length === 0}
        <p class="gh-meta gh-builder-para">{p2p3CopyOf(locale, 'builderNoRuns')}</p>
      {:else}
        <div class="gh-stack">
          {#each runs as run (run.id)}
            <div class="gh-builder-row" data-testid="builder-run-row">
              <div class="gh-row gh-row--between">
                <div class="gh-row">
                  <span
                    class="gh-chip {run.state === 'failed' ? 'gh-chip--critical' : run.state === 'completed' ? 'gh-chip--success' : 'gh-chip--info'}"
                  >
                    {run.state}
                  </span>
                  {#if run.test}
                    <span class="gh-chip gh-chip--brand">
                      {p2p3CopyOf(locale, 'builderTestRunBadge')}
                    </span>
                  {/if}
                  <span class="gh-meta gh-mono">v{run.version}</span>
                  {#if run.runId}
                    <a class="gh-link gh-meta" href={href(`/runs/${run.runId}`)}>{run.runId}</a>
                  {/if}
                </div>
                <span class="gh-meta">
                  {formatDateTime(run.startedAt, locale, clock24h)}
                  · {formatDurationMs(Number(run.startedAt), run.endedAt ? Number(run.endedAt) : null)}
                </span>
              </div>
              {#if run.summary}
                <p class="gh-meta gh-builder-para">{run.summary}</p>
              {/if}
            </div>
          {/each}
        </div>
      {/if}
    </section>
  {/if}
</section>

<style>
  .gh-builder-para {
    margin: 0;
  }

  .gh-step-list {
    margin: 0;
    padding: 0;
    list-style: none;
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s2);
  }

  .gh-builder-row {
    padding: var(--gh-space-s3);
    border-radius: var(--gh-radius-card);
    border: 1px solid var(--gh-color-border-default);
    background: var(--gh-color-surface-primary);
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s2);
  }

  .gh-builder-code {
    margin: 0;
    padding: var(--gh-space-s2);
    border-radius: var(--gh-radius-button);
    background: var(--gh-color-surface-secondary);
    color: var(--gh-color-text-primary);
    white-space: pre-wrap;
    overflow-x: auto;
  }
</style>
