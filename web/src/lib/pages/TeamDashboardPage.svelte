<script lang="ts">
  // P15 Team dashboard & drill-down — H5 read-only view (Level R) (Dev Plan §11.1, §14.1, WP-220, WP-222).
  // - Read-only desktop continuation banner ("Continue in the desktop app" / "请在桌面端继续")
  // - Today's team status (`TeamService.GetToday`)
  // - Interactive read-only drilldown (`TeamService.GetDrilldown`) by person or project
  // - Active-time view ON by default (`privacy.active_time.enabled == true`);
  //   when turned off, replaced by "Active time is not recorded on this hub" / "本中枢未记录活跃时间"
  // - Zero private threads (D2); zero removed v5 Q17 banner

  import { create } from '@bufbuild/protobuf';
  import { onMount } from 'svelte';
  import { TimeRangeSchema } from '$lib/gen/guildhall/v1/common_pb';
  import {
    GetSettingsRequestSchema,
    SettingScope,
    SettingsService
  } from '$lib/gen/guildhall/v1/settings_pb';
  import {
    GetDrilldownRequestSchema,
    GetTodayRequestSchema,
    TeamService,
    type DrilldownDay,
    type TeamMemberToday,
    type TeamProjectToday
  } from '$lib/gen/guildhall/v1/team_pb';
  import { formatClockTime, localeStore, tStore } from '$lib/l10n';
  import { parseGuildError } from '$lib/net';
  import { authStore, type AuthStore } from '$lib/state';
  import Icon from '$lib/components/Icon.svelte';
  import ReadOnlyDesktopBanner from './ReadOnlyDesktopBanner.svelte';
  import { copyOf } from './copy';
  import { p2p3CopyOf } from './copyP2P3';
  import { formatCostMicro, shiftDateIso, toDateInputValue } from './format';
  import { formatActiveMinutes, parseBoolSetting } from './p2p3Helpers';
  import './styles.css';

  export interface TeamDrilldownData {
    readonly kind: 'person' | 'project';
    readonly id: string;
    readonly label: string;
    readonly days: readonly DrilldownDay[];
    readonly threadIds: readonly string[];
  }

  export interface TeamDashboardPageData {
    readonly date: string;
    readonly members: readonly TeamMemberToday[];
    readonly projects: readonly TeamProjectToday[];
    readonly activeTimeEnabled?: boolean;
    readonly drilldown?: TeamDrilldownData | null;
  }

  export interface TeamDashboardPageApi {
    getToday: (date: string) => Promise<{
      date: string;
      members: readonly TeamMemberToday[];
      projects: readonly TeamProjectToday[];
      activeTimeEnabled?: boolean;
    }>;
    getDrilldown: (target: { person?: string; project?: string }) => Promise<{
      days: readonly DrilldownDay[];
      threadIds: readonly string[];
    }>;
  }

  interface Props {
    initialDate?: string;
    initialPerson?: string;
    initialProject?: string;
    auth?: AuthStore;
    initialData?: TeamDashboardPageData;
    api?: TeamDashboardPageApi;
    baseHref?: string;
  }

  let {
    initialDate = '',
    initialPerson = '',
    initialProject = '',
    auth = authStore,
    initialData,
    api,
    baseHref = ''
  }: Props = $props();

  let authState = $derived($auth);
  let locale = $derived($localeStore);
  let t = $derived($tStore);
  let clock24h = $derived(authState.me?.clock24h ?? true);

  let selectedDate = $state(toDateInputValue(new Date()));
  let members = $state<readonly TeamMemberToday[]>([]);
  let projects = $state<readonly TeamProjectToday[]>([]);
  // V6 Q17 / WP-220: active-time view ON by default unless admin turns `privacy.active_time.enabled` off.
  let activeTimeEnabled = $state(true);
  let drilldown = $state<TeamDrilldownData | null>(null);

  let loading = $state(false);
  let drilldownLoading = $state(false);
  let errorText = $state('');

  $effect(() => {
    if (initialData) {
      selectedDate = initialData.date || toDateInputValue(new Date());
      members = initialData.members;
      projects = initialData.projects;
      activeTimeEnabled = initialData.activeTimeEnabled ?? true;
      if (initialData.drilldown !== undefined) {
        drilldown = initialData.drilldown;
      }
      return;
    }
    if (initialDate && /^\d{4}-\d{2}-\d{2}$/.test(initialDate)) {
      selectedDate = initialDate;
    }
  });

  function href(path: string): string {
    return `${baseHref}${path}`;
  }

  async function loadToday(date: string): Promise<void> {
    if (initialData && !api) return;
    loading = true;
    errorText = '';
    try {
      if (api) {
        const res = await api.getToday(date);
        selectedDate = res.date || date;
        members = res.members;
        projects = res.projects;
        if (res.activeTimeEnabled !== undefined) {
          activeTimeEnabled = res.activeTimeEnabled;
        }
      } else {
        const teamSvc = auth.guildClient.service(TeamService);
        const settingsSvc = auth.guildClient.service(SettingsService);
        const [todayRes, settingRes] = await Promise.allSettled([
          teamSvc.getToday(create(GetTodayRequestSchema, { date })),
          settingsSvc.getSettings(
            create(GetSettingsRequestSchema, {
              scope: SettingScope.HUB,
              keys: ['privacy.active_time.enabled']
            })
          )
        ]);

        if (todayRes.status === 'fulfilled') {
          selectedDate = todayRes.value.date || date;
          members = todayRes.value.members;
          projects = todayRes.value.projects;
        } else {
          errorText = parseGuildError(todayRes.reason).message;
        }

        if (settingRes.status === 'fulfilled') {
          const item = settingRes.value.settings.find(
            (s) => s.key === 'privacy.active_time.enabled'
          );
          activeTimeEnabled = parseBoolSetting(item?.valueJson, true);
        } else {
          activeTimeEnabled = true;
        }
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      loading = false;
    }
  }

  async function openDrilldown(kind: 'person' | 'project', id: string, label: string): Promise<void> {
    drilldownLoading = true;
    errorText = '';
    try {
      if (api) {
        const res = await api.getDrilldown(kind === 'person' ? { person: id } : { project: id });
        drilldown = { kind, id, label, days: res.days, threadIds: res.threadIds };
      } else {
        const teamSvc = auth.guildClient.service(TeamService);
        const to = BigInt(Date.now());
        const from = to - BigInt(14 * 24 * 60 * 60 * 1000);
        const resp = await teamSvc.getDrilldown(
          create(GetDrilldownRequestSchema, {
            person: kind === 'person' ? id : '',
            project: kind === 'project' ? id : '',
            time: create(TimeRangeSchema, { from, to })
          })
        );
        drilldown = { kind, id, label, days: resp.days, threadIds: resp.threadIds };
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      drilldownLoading = false;
    }
  }

  onMount(() => {
    if (initialData) return;
    void (async () => {
      await loadToday(selectedDate);
      if (initialPerson) {
        const m = members.find((x) => x.member?.memberId === initialPerson);
        await openDrilldown('person', initialPerson, m?.member?.name || initialPerson);
      } else if (initialProject) {
        const p = projects.find((x) => x.projectId === initialProject);
        await openDrilldown('project', initialProject, p?.name || initialProject);
      }
    })();
  });

  function changeDate(nextDate: string): void {
    if (!nextDate) return;
    selectedDate = nextDate;
    void loadToday(nextDate);
  }

  let totalBuilds = $derived(projects.reduce((acc, p) => acc + p.jobs, 0));
  let totalTurns = $derived(projects.reduce((acc, p) => acc + p.turns, 0));
</script>

<section class="gh-page" aria-labelledby="p15-title" data-testid="page-p15-team">
  <header class="gh-page-header">
    <div class="gh-page-title-group">
      <Icon name="on-duty" size="lg" />
      <div>
        <h1 id="p15-title" class="gh-page-title">{p2p3CopyOf(locale, 'teamTitle')}</h1>
        <p class="gh-page-subtitle">{p2p3CopyOf(locale, 'teamSubtitle')}</p>
      </div>
    </div>

    <div class="gh-row">
      <button
        type="button"
        class="gh-btn gh-btn--sm"
        onclick={() => changeDate(shiftDateIso(selectedDate, -1))}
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
      >
        {copyOf(locale, 'dailyLogNextDay')}
      </button>
    </div>
  </header>

  <ReadOnlyDesktopBanner
    desktopUrl="guildhall://team"
    hint={p2p3CopyOf(locale, 'desktopEditHint')}
  />

  {#if errorText}
    <div class="gh-card gh-card--critical" role="alert">{errorText}</div>
  {/if}

  <!-- Summary strip -->
  <div class="gh-grid gh-grid--auto">
    <div class="gh-card gh-card--tinted">
      <span class="gh-meta">{t('team.dashboard.today')} · {selectedDate}</span>
      <strong>{t('team.dashboard.activeMembers', { n: members.length })}</strong>
    </div>
    <div class="gh-card gh-card--tinted">
      <span class="gh-meta">{p2p3CopyOf(locale, 'teamColJobs')}</span>
      <strong>{t('team.dashboard.buildsToday', { n: totalBuilds })}</strong>
    </div>
    <div class="gh-card gh-card--tinted">
      <span class="gh-meta">{p2p3CopyOf(locale, 'teamColTurns')}</span>
      <strong>{totalTurns}</strong>
    </div>
    <div class="gh-card gh-card--tinted">
      <span class="gh-meta">{p2p3CopyOf(locale, 'privateThreadExcludedBadge')}</span>
      <span class="gh-meta">{p2p3CopyOf(locale, 'sharedThreadsOnlyNote')}</span>
    </div>
  </div>

  <!-- Active time off notice ONLY when admin turned privacy.active_time.enabled off -->
  {#if !activeTimeEnabled}
    <aside class="gh-card gh-card--tinted" data-testid="team-active-time-disabled">
      <div class="gh-row">
        <Icon name="privacy" size="sm" />
        <strong>{p2p3CopyOf(locale, 'activeTimeNotRecorded')}</strong>
      </div>
    </aside>
  {/if}

  {#if loading && members.length === 0 && projects.length === 0}
    <div class="gh-empty">{t('common.loading')}</div>
  {:else}
    <!-- Members today -->
    <section class="gh-card" aria-labelledby="p15-members-heading" data-testid="team-members-section">
      <h2 id="p15-members-heading" class="gh-section-heading">
        {p2p3CopyOf(locale, 'teamMembersHeading')}
      </h2>

      {#if members.length === 0}
        <p class="gh-meta gh-team-para">{p2p3CopyOf(locale, 'teamNoMembers')}</p>
      {:else}
        <div class="gh-stack">
          {#each members as item (item.member?.memberId || item.prompts)}
            {@const memberId = item.member?.memberId || ''}
            {@const displayName = item.member?.name || memberId}
            <div class="gh-team-row" data-testid="team-member-row">
              <div class="gh-row gh-row--between">
                <div class="gh-row">
                  <strong>{displayName}</strong>
                  {#if item.focusUntil !== undefined && Number(item.focusUntil) > 0}
                    <span class="gh-chip gh-chip--ai">
                      {p2p3CopyOf(locale, 'teamFocusUntil')}
                      {formatClockTime(Number(item.focusUntil), locale, clock24h)}
                    </span>
                  {/if}
                </div>

                {#if memberId}
                  <button
                    type="button"
                    class="gh-btn gh-btn--sm"
                    onclick={() => openDrilldown('person', memberId, displayName)}
                    data-testid="team-drilldown-member-btn"
                  >
                    {p2p3CopyOf(locale, 'teamInspect')}
                  </button>
                {/if}
              </div>

              <div class="gh-row">
                {#if activeTimeEnabled}
                  <span class="gh-chip gh-chip--brand" data-testid="team-member-active-time">
                    {p2p3CopyOf(locale, 'teamColActiveTime')}:
                    {formatActiveMinutes(item.activeMinutes, locale)}
                  </span>
                {/if}
                <span class="gh-chip">
                  {p2p3CopyOf(locale, 'teamColPrompts')}: {item.prompts}
                </span>
                <span class="gh-chip">
                  {p2p3CopyOf(locale, 'teamColTurns')}: {item.turns}
                </span>
                <span class="gh-chip gh-chip--info">
                  {p2p3CopyOf(locale, 'teamColJobs')}: {item.jobs}
                </span>
                {#each item.projectIds as pid (pid)}
                  <a class="gh-chip gh-link" href={href(`/projects/${pid}`)}>{pid}</a>
                {/each}
              </div>
            </div>
          {/each}
        </div>
      {/if}
    </section>

    <!-- Projects today -->
    <section class="gh-card" aria-labelledby="p15-projects-heading" data-testid="team-projects-section">
      <h2 id="p15-projects-heading" class="gh-section-heading">
        {p2p3CopyOf(locale, 'teamProjectsHeading')}
      </h2>

      {#if projects.length === 0}
        <p class="gh-meta gh-team-para">{p2p3CopyOf(locale, 'teamNoProjects')}</p>
      {:else}
        <div class="gh-stack">
          {#each projects as proj (proj.projectId)}
            <div class="gh-team-row" data-testid="team-project-row">
              <div class="gh-row gh-row--between">
                <div class="gh-row">
                  <a class="gh-link" href={href(`/projects/${proj.projectId}`)}>
                    <strong>{proj.name || proj.projectId}</strong>
                  </a>
                  <span class="gh-meta gh-mono">{proj.projectId}</span>
                </div>
                <button
                  type="button"
                  class="gh-btn gh-btn--sm"
                  onclick={() =>
                    openDrilldown('project', proj.projectId, proj.name || proj.projectId)}
                  data-testid="team-drilldown-project-btn"
                >
                  {p2p3CopyOf(locale, 'teamInspect')}
                </button>
              </div>
              <div class="gh-row">
                <span class="gh-chip gh-chip--brand">
                  {p2p3CopyOf(locale, 'teamColTurns')}: {proj.turns}
                </span>
                <span class="gh-chip gh-chip--info">
                  {p2p3CopyOf(locale, 'teamColJobs')}: {proj.jobs}
                </span>
                {#if proj.failedJobs > 0}
                  <span class="gh-chip gh-chip--critical">
                    {p2p3CopyOf(locale, 'analyticsFailedJobs')}: {proj.failedJobs}
                  </span>
                {/if}
                <span class="gh-meta">
                  {p2p3CopyOf(locale, 'teamColSpend')}: {formatCostMicro(proj.spendMicro)}
                </span>
              </div>
            </div>
          {/each}
        </div>
      {/if}
    </section>

    <!-- Drilldown panel (P15) -->
    <section class="gh-card gh-card--info" aria-labelledby="p15-drilldown-heading" data-testid="team-drilldown-panel">
      <div class="gh-row gh-row--between">
        <h2 id="p15-drilldown-heading" class="gh-section-heading">
          {p2p3CopyOf(locale, 'teamDrilldownTitle')}
          {#if drilldown}
            · {drilldown.kind === 'person'
              ? p2p3CopyOf(locale, 'teamDrilldownPerson')
              : p2p3CopyOf(locale, 'teamDrilldownProject')}: {drilldown.label}
          {/if}
        </h2>
        {#if drilldown}
          <button
            type="button"
            class="gh-btn gh-btn--sm"
            onclick={() => (drilldown = null)}
          >
            {p2p3CopyOf(locale, 'teamDrilldownClose')}
          </button>
        {/if}
      </div>

      {#if drilldownLoading}
        <p class="gh-meta gh-team-para">{t('common.loading')}</p>
      {:else if !drilldown}
        <p class="gh-meta gh-team-para">{p2p3CopyOf(locale, 'teamDrilldownSelectHint')}</p>
      {:else}
        <div class="gh-stack">
          <strong class="gh-meta">{p2p3CopyOf(locale, 'teamDrilldownSeries')}</strong>
          {#if drilldown.days.length === 0}
            <p class="gh-meta gh-team-para">{copyOf(locale, 'noData')}</p>
          {:else}
            {#each drilldown.days as day (day.date)}
              <div class="gh-row gh-row--between gh-team-row" data-testid="team-drilldown-day-row">
                <strong class="gh-mono">{day.date}</strong>
                <div class="gh-row">
                  {#if activeTimeEnabled}
                    <span class="gh-chip gh-chip--brand">
                      {formatActiveMinutes(day.activeMinutes, locale)}
                    </span>
                  {/if}
                  <span class="gh-chip">{p2p3CopyOf(locale, 'teamColPrompts')}: {day.prompts}</span>
                  <span class="gh-chip">{p2p3CopyOf(locale, 'teamColTurns')}: {day.turns}</span>
                  <span class="gh-chip gh-chip--info">{p2p3CopyOf(locale, 'teamColJobs')}: {day.jobs}</span>
                  <span class="gh-meta">{formatCostMicro(day.spendMicro)}</span>
                </div>
              </div>
            {/each}
          {/if}

          <strong class="gh-meta">{p2p3CopyOf(locale, 'teamDrilldownThreads')}</strong>
          {#if drilldown.threadIds.length === 0}
            <p class="gh-meta gh-team-para">{p2p3CopyOf(locale, 'teamDrilldownNoThreads')}</p>
          {:else}
            <div class="gh-row">
              {#each drilldown.threadIds as tid (tid)}
                <a class="gh-chip gh-link" href={href(`/threads/${tid}`)} data-testid="team-drilldown-thread">
                  {tid}
                </a>
              {/each}
            </div>
          {/if}
        </div>
      {/if}
    </section>
  {/if}
</section>

<style>
  .gh-team-para {
    margin: 0;
  }

  .gh-team-row {
    padding: var(--gh-space-s3);
    border-radius: var(--gh-radius-card);
    border: 1px solid var(--gh-color-border-default);
    background: var(--gh-color-surface-primary);
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s2);
  }
</style>
