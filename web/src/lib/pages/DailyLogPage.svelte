<script lang="ts">
  // P25 Daily log & daily updates (Dev Plan §11.1, §14.1, WP-161, WP-201, WP-222; P3 PR test reports).
  // - 08:05 personal daily update draft, inline edit, and Confirm (`BriefService.ConfirmDailyUpdate`)
  // - Date selector, project filter, kind filter, chronological entries from runs/PRs/builds
  //   with structured P3 PR test report summaries.

  import { create } from '@bufbuild/protobuf';
  import { onMount } from 'svelte';
  import {
    BriefService,
    ConfirmDailyUpdateRequestSchema,
    GetDailyUpdateRequestSchema,
    ReportState,
    type Report
  } from '$lib/gen/guildhall/v1/brief_pb';
  import {
    DailyLogService,
    GetDailyLogRequestSchema,
    ListEntriesRequestSchema,
    type DailyLogEntry
  } from '$lib/gen/guildhall/v1/dailylog_pb';
  import {
    ListProjectsRequestSchema,
    ProjectService,
    type Project
  } from '$lib/gen/guildhall/v1/project_pb';
  import { formatClockTime, localeStore, tStore } from '$lib/l10n';
  import { createIdempotencyKey, parseGuildError } from '$lib/net';
  import { authStore, type AuthStore } from '$lib/state';
  import Icon from '$lib/components/Icon.svelte';
  import { copyOf } from './copy';
  import { p2p3CopyOf } from './copyP2P3';
  import { extractPrTestSummary, shiftDateIso, toDateInputValue } from './format';
  import { parseReportMarkdown } from './p2p3Helpers';
  import './styles.css';

  export interface DailyUpdateDraftState {
    readonly update: Report | null;
    readonly confirmed: boolean;
  }

  export interface DailyLogPageData {
    readonly date: string;
    readonly summary?: string;
    readonly entries: readonly DailyLogEntry[];
    readonly projects?: readonly Project[];
    readonly dailyUpdate?: DailyUpdateDraftState | null;
  }

  export interface DailyLogPageApi {
    loadDay: (projectId: string, date: string) => Promise<{ entries: readonly DailyLogEntry[]; summary: string }>;
    listProjects?: () => Promise<readonly Project[]>;
    getDailyUpdate?: (date: string, projectId: string) => Promise<DailyUpdateDraftState | null>;
    confirmDailyUpdate?: (reportId: string, bodyMarkdown: string) => Promise<Report>;
  }

  interface Props {
    initialDate?: string;
    auth?: AuthStore;
    initialData?: DailyLogPageData;
    api?: DailyLogPageApi;
    baseHref?: string;
  }

  let { initialDate = '', auth = authStore, initialData, api, baseHref = '' }: Props = $props();

  let authState = $derived($auth);
  let locale = $derived($localeStore);
  let t = $derived($tStore);

  let selectedDate = $state(toDateInputValue(new Date()));
  let projectFilter = $state('all');
  let kindFilter = $state('all');
  let entries = $state<readonly DailyLogEntry[]>([]);
  let summary = $state('');
  let projects = $state<readonly Project[]>([]);
  let loading = $state(false);
  let errorText = $state('');

  // WP-222 P25 08:05 personal daily update draft + inline edit + confirm state
  let dailyUpdate = $state<Report | null>(null);
  let dailyUpdateConfirmed = $state(false);
  let editingUpdate = $state(false);
  let draftText = $state('');
  let confirmingUpdate = $state(false);
  let confirmSuccess = $state(false);

  $effect(() => {
    if (initialData) {
      selectedDate = initialData.date;
      entries = initialData.entries;
      summary = initialData.summary ?? '';
      projects = initialData.projects ?? [];
      if (initialData.dailyUpdate !== undefined) {
        dailyUpdate = initialData.dailyUpdate?.update ?? null;
        dailyUpdateConfirmed = initialData.dailyUpdate?.confirmed ?? false;
        draftText = initialData.dailyUpdate?.update?.bodyMarkdown ?? '';
      }
      return;
    }
    if (initialDate && /^\d{4}-\d{2}-\d{2}$/.test(initialDate)) {
      selectedDate = initialDate;
    }
  });

  async function loadDay(date: string, projectId: string): Promise<void> {
    if (initialData && !api) return;
    loading = true;
    errorText = '';
    confirmSuccess = false;
    editingUpdate = false;
    const targetProject = projectId === 'all' ? '' : projectId;
    try {
      if (api) {
        const [logRes, updateRes] = await Promise.all([
          api.loadDay(targetProject, date),
          api.getDailyUpdate
            ? api.getDailyUpdate(date, targetProject).catch(() => null)
            : Promise.resolve(null)
        ]);
        entries = logRes.entries;
        summary = logRes.summary;
        if (updateRes !== null) {
          dailyUpdate = updateRes.update;
          dailyUpdateConfirmed = updateRes.confirmed;
          draftText = updateRes.update?.bodyMarkdown ?? '';
        }
      } else {
        const svc = auth.guildClient.service(DailyLogService);
        const briefSvc = auth.guildClient.service(BriefService);

        const [logResult, updateResult] = await Promise.allSettled([
          projectId !== 'all'
            ? svc
                .getDailyLog(create(GetDailyLogRequestSchema, { project: projectId, date }))
                .then((r) => ({ entries: r.entries, summary: r.summary }))
            : svc
                .listEntries(
                  create(ListEntriesRequestSchema, {
                    project: '',
                    fromDate: date,
                    toDate: date
                  })
                )
                .then((r) => ({ entries: r.entries, summary: '' })),
          briefSvc.getDailyUpdate(
            create(GetDailyUpdateRequestSchema, { date, projectId: targetProject })
          )
        ]);

        if (logResult.status === 'fulfilled') {
          entries = logResult.value.entries;
          summary = logResult.value.summary;
        } else {
          errorText = parseGuildError(logResult.reason).message;
        }

        if (updateResult.status === 'fulfilled') {
          dailyUpdate = updateResult.value.update ?? null;
          dailyUpdateConfirmed = updateResult.value.confirmed;
          draftText = updateResult.value.update?.bodyMarkdown ?? '';
        } else {
          dailyUpdate = null;
          dailyUpdateConfirmed = false;
          draftText = '';
        }
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      loading = false;
    }
  }

  onMount(() => {
    if (initialData) return;
    void (async () => {
      try {
        if (api?.listProjects) {
          projects = await api.listProjects();
        } else {
          const projSvc = auth.guildClient.service(ProjectService);
          const resp = await projSvc.listProjects(create(ListProjectsRequestSchema, {}));
          projects = resp.projects;
        }
      } catch {
        // Proceed with entries even if projects list fails.
      }
      await loadDay(selectedDate, projectFilter);
    })();
  });

  function changeDate(nextDate: string): void {
    selectedDate = nextDate;
    void loadDay(nextDate, projectFilter);
  }

  function changeProject(nextProject: string): void {
    projectFilter = nextProject;
    void loadDay(selectedDate, nextProject);
  }

  function startEditDraft(): void {
    draftText = dailyUpdate?.bodyMarkdown ?? '';
    editingUpdate = true;
    confirmSuccess = false;
  }

  function cancelEditDraft(): void {
    draftText = dailyUpdate?.bodyMarkdown ?? '';
    editingUpdate = false;
  }

  async function handleConfirmDailyUpdate(): Promise<void> {
    if (!dailyUpdate) return;
    confirmingUpdate = true;
    errorText = '';
    const bodyToSend = editingUpdate ? draftText.trim() : dailyUpdate.bodyMarkdown;
    try {
      if (api?.confirmDailyUpdate) {
        const updated = await api.confirmDailyUpdate(dailyUpdate.id, bodyToSend);
        dailyUpdate = updated;
        draftText = updated.bodyMarkdown;
      } else {
        const briefSvc = auth.guildClient.service(BriefService);
        const resp = await briefSvc.confirmDailyUpdate(
          create(ConfirmDailyUpdateRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            reportId: dailyUpdate.id,
            bodyMarkdown: bodyToSend
          })
        );
        if (resp.update) {
          dailyUpdate = resp.update;
          draftText = resp.update.bodyMarkdown;
        }
      }
      dailyUpdateConfirmed = true;
      editingUpdate = false;
      confirmSuccess = true;
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      confirmingUpdate = false;
    }
  }

  let parsedDailyUpdate = $derived(parseReportMarkdown(dailyUpdate?.bodyMarkdown));

  let filteredEntries = $derived.by(() => {
    return entries
      .filter((e) => {
        if (projectFilter !== 'all' && e.projectId !== projectFilter) return false;
        if (kindFilter !== 'all' && e.kind !== kindFilter) return false;
        return true;
      })
      .sort((a, b) => Number(b.at) - Number(a.at));
  });

  function kindChipClass(kind: string): string {
    if (kind === 'pr') return 'gh-chip--brand';
    if (kind === 'build') return 'gh-chip--info';
    if (kind === 'decision' || kind === 'stage') return 'gh-chip--ai';
    return '';
  }
</script>

<section class="gh-page" aria-labelledby="p25-title" data-testid="page-p25-daily-log">
  <header class="gh-page-header">
    <div class="gh-page-title-group">
      <Icon name="brief" size="lg" />
      <div>
        <h1 id="p25-title" class="gh-page-title">{t('dailylog.title')}</h1>
        <p class="gh-page-subtitle">{selectedDate}</p>
      </div>
    </div>

    <div class="gh-row">
      <button
        type="button"
        class="gh-btn gh-btn--sm"
        onclick={() => changeDate(shiftDateIso(selectedDate, -1))}
        data-testid="daily-log-prev-btn"
      >
        {copyOf(locale, 'dailyLogPrevDay')}
      </button>
      <button
        type="button"
        class="gh-btn gh-btn--sm"
        onclick={() => changeDate(toDateInputValue(new Date()))}
      >
        {copyOf(locale, 'dailyLogToday')}
      </button>
      <button
        type="button"
        class="gh-btn gh-btn--sm"
        onclick={() => changeDate(shiftDateIso(selectedDate, 1))}
        data-testid="daily-log-next-btn"
      >
        {copyOf(locale, 'dailyLogNextDay')}
      </button>
    </div>
  </header>

  <!-- WP-222 Personal 08:05 daily update draft, inline edit, and Confirm flow -->
  {#if dailyUpdate || initialData?.dailyUpdate !== undefined}
    <section
      class="gh-card {dailyUpdateConfirmed ? 'gh-card--tinted' : 'gh-card--ai'}"
      aria-labelledby="p25-update-heading"
      data-testid="daily-update-section"
    >
      <div class="gh-row gh-row--between">
        <div class="gh-row">
          <Icon name="ai-sparkle" size="sm" />
          <h2 id="p25-update-heading" class="gh-section-heading">
            {p2p3CopyOf(locale, 'dailyUpdateTitle')}
          </h2>
          {#if dailyUpdate}
            {#if dailyUpdateConfirmed}
              <span class="gh-chip gh-chip--success" data-testid="daily-update-confirmed-badge">
                {p2p3CopyOf(locale, 'dailyUpdateConfirmedBadge')}
              </span>
            {:else if dailyUpdate.state === ReportState.MISSED}
              <span class="gh-chip gh-chip--warning">
                {p2p3CopyOf(locale, 'dailyUpdateMissedBadge')}
              </span>
            {:else}
              <span class="gh-chip gh-chip--brand" data-testid="daily-update-draft-badge">
                {p2p3CopyOf(locale, 'dailyUpdateDraftBadge')}
              </span>
            {/if}
          {/if}
        </div>

        {#if dailyUpdate && !editingUpdate}
          <div class="gh-row">
            <button
              type="button"
              class="gh-btn gh-btn--sm"
              onclick={startEditDraft}
              data-testid="daily-update-edit-btn"
            >
              {p2p3CopyOf(locale, 'dailyUpdateEdit')}
            </button>
            {#if !dailyUpdateConfirmed}
              <button
                type="button"
                class="gh-btn gh-btn--primary gh-btn--sm"
                disabled={confirmingUpdate}
                onclick={handleConfirmDailyUpdate}
                data-testid="daily-update-confirm-btn"
              >
                {confirmingUpdate
                  ? p2p3CopyOf(locale, 'dailyUpdateConfirming')
                  : p2p3CopyOf(locale, 'dailyUpdateConfirm')}
              </button>
            {/if}
          </div>
        {/if}
      </div>

      <p class="gh-meta gh-entry-body">{p2p3CopyOf(locale, 'dailyUpdateSubtitle')}</p>

      {#if !dailyUpdate}
        <p class="gh-meta gh-entry-body" data-testid="daily-update-empty">
          {p2p3CopyOf(locale, 'dailyUpdateEmpty')}
        </p>
      {:else if editingUpdate}
        <div class="gh-stack" data-testid="daily-update-edit-form">
          <label class="gh-meta" for="p25-update-textarea">
            {p2p3CopyOf(locale, 'dailyUpdateEditorLabel')}
          </label>
          <textarea
            id="p25-update-textarea"
            class="gh-textarea gh-mono"
            rows="6"
            bind:value={draftText}
            data-testid="daily-update-editor"
          ></textarea>
          <div class="gh-row">
            <button
              type="button"
              class="gh-btn gh-btn--primary gh-btn--sm"
              disabled={confirmingUpdate || draftText.trim() === ''}
              onclick={handleConfirmDailyUpdate}
              data-testid="daily-update-save-confirm-btn"
            >
              {confirmingUpdate
                ? p2p3CopyOf(locale, 'dailyUpdateConfirming')
                : p2p3CopyOf(locale, 'dailyUpdateSaveConfirm')}
            </button>
            <button
              type="button"
              class="gh-btn gh-btn--sm"
              disabled={confirmingUpdate}
              onclick={cancelEditDraft}
              data-testid="daily-update-cancel-btn"
            >
              {p2p3CopyOf(locale, 'dailyUpdateCancelEdit')}
            </button>
          </div>
        </div>
      {:else}
        <div class="gh-stack" data-testid="daily-update-body">
          {#if parsedDailyUpdate.intro.length > 0}
            {#each parsedDailyUpdate.intro as line, i (i)}
              <p class="gh-entry-body">{line}</p>
            {/each}
          {/if}
          {#each parsedDailyUpdate.sections as sec, si (si)}
            <div class="gh-stack">
              {#if sec.heading}
                <strong class="gh-meta">{sec.heading}</strong>
              {/if}
              {#each sec.paragraphs as para, pi (pi)}
                <p class="gh-entry-body">{para}</p>
              {/each}
              {#if sec.bullets.length > 0}
                <ul class="gh-update-list">
                  {#each sec.bullets as b, bi (bi)}
                    <li>{b}</li>
                  {/each}
                </ul>
              {/if}
            </div>
          {/each}
          {#if parsedDailyUpdate.intro.length === 0 && parsedDailyUpdate.sections.length === 0 && dailyUpdate.bodyMarkdown}
            <p class="gh-entry-body">{dailyUpdate.bodyMarkdown}</p>
          {/if}
        </div>
      {/if}

      {#if confirmSuccess}
        <p class="gh-meta gh-entry-body" role="status" data-testid="daily-update-confirm-status">
          {p2p3CopyOf(locale, 'dailyUpdateConfirmedNotice')}
        </p>
      {/if}
    </section>
  {/if}

  <div class="gh-card">
    <div class="gh-daily-controls">
      <input
        type="date"
        class="gh-input"
        value={selectedDate}
        aria-label="Date"
        onchange={(e) => changeDate((e.currentTarget as HTMLInputElement).value)}
        data-testid="daily-log-date-input"
      />
      <select
        class="gh-select"
        value={projectFilter}
        aria-label={t('thread.new.project')}
        onchange={(e) => changeProject((e.currentTarget as HTMLSelectElement).value)}
        data-testid="daily-log-project-filter"
      >
        <option value="all">{copyOf(locale, 'dailyLogAllProjects')}</option>
        {#each projects as p (p.id)}
          <option value={p.id}>{p.name}</option>
        {/each}
      </select>
    </div>

    <div class="gh-tabs" role="tablist">
      {#each ['all', 'pr', 'build', 'commit', 'decision', 'stage', 'note'] as k (k)}
        <button
          type="button"
          role="tab"
          aria-selected={kindFilter === k}
          class="gh-tab"
          class:gh-tab--active={kindFilter === k}
          onclick={() => (kindFilter = k)}
        >
          {k === 'all' ? copyOf(locale, 'all') : k}
        </button>
      {/each}
    </div>
  </div>

  {#if summary}
    <aside class="gh-card gh-card--info" data-testid="daily-log-summary">
      <strong>{copyOf(locale, 'dailyLogSummary')}</strong>
      <p class="gh-entry-body">{summary}</p>
    </aside>
  {/if}

  {#if errorText}
    <div class="gh-card gh-card--critical" role="alert">{errorText}</div>
  {/if}

  {#if loading && entries.length === 0}
    <div class="gh-empty">{t('common.loading')}</div>
  {:else if filteredEntries.length === 0}
    <div class="gh-empty">{t('dailylog.empty', { date: selectedDate })}</div>
  {:else}
    <div class="gh-stack">
      {#each filteredEntries as entry (entry.id)}
        {@const prTests = entry.kind === 'pr' ? extractPrTestSummary(entry.body) : null}
        <article class="gh-card" data-testid="daily-log-entry">
          <div class="gh-row gh-row--between">
            <div class="gh-row">
              <span class="gh-chip {kindChipClass(entry.kind)}">{entry.kind}</span>
              {#if entry.projectId}
                <a class="gh-link gh-meta" href={`${baseHref}/projects/${entry.projectId}`}>
                  {entry.projectId}
                </a>
              {/if}
              {#if entry.ref}
                <span class="gh-meta gh-mono">{entry.ref}</span>
              {/if}
            </div>
            <span class="gh-meta">
              {formatClockTime(Number(entry.at), locale, authState.me?.clock24h ?? true)}
            </span>
          </div>

          <p class="gh-entry-body">{entry.body}</p>

          {#if prTests}
            <div class="gh-row" data-testid="pr-test-report-summary">
              <span class="gh-chip gh-chip--info">{copyOf(locale, 'dailyLogPrTests')}</span>
              <span class="gh-chip gh-chip--success">
                {prTests.passed} {copyOf(locale, 'dailyLogPassed')}
              </span>
              <span class="gh-chip {prTests.failed > 0 ? 'gh-chip--critical' : ''}">
                {prTests.failed} {copyOf(locale, 'dailyLogFailed')}
              </span>
            </div>
          {/if}
        </article>
      {/each}
    </div>
  {/if}
</section>

<style>
  .gh-daily-controls {
    display: grid;
    grid-template-columns: 1fr;
    gap: var(--gh-space-s2);
  }

  @media (min-width: 640px) {
    .gh-daily-controls {
      grid-template-columns: 1fr 1fr;
    }
  }

  .gh-entry-body {
    margin: 0;
    font-size: var(--gh-type-body-compact-size);
    line-height: var(--gh-type-body-compact-line-height);
    white-space: pre-wrap;
  }

  .gh-update-list {
    margin: 0;
    padding-left: var(--gh-space-s5);
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s1);
    font-size: var(--gh-type-body-compact-size);
    line-height: var(--gh-type-body-compact-line-height);
  }
</style>
