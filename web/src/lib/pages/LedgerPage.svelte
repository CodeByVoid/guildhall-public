<script lang="ts">
  // P24 Usage & activity ledger — H5 read-only view (Level R) (Dev Plan §11.1, §14.1, WP-185, WP-220, WP-222).
  // V6 invariants strictly enforced:
  //   1. Permanent "What is recorded / never recorded" card (`WhatIsRecordedCard`, `privacy.card.title`)
  //   2. Active-time view ON by default (`privacy.active_time.enabled == true`);
  //      replaced by "Active time is not recorded on this hub" / "本中枢未记录活跃时间" ONLY when disabled
  //   3. ZERO removed v5 Q17 banner!
  //   4. Nullable budgets display "Unlimited" / "不限" (`budget.unlimited`) with ZERO budget.warn /
  //      budget.banner / budget.wait or stop strings when null (Q6, R50)
  //   5. Read-only Level R with "Continue in the desktop app" / "请在桌面端继续" banner; zero enabled mutations

  import { create } from '@bufbuild/protobuf';
  import { onMount } from 'svelte';
  import type { Budget } from '$lib/gen/guildhall/v1/admin_pb';
  import { TimeRangeSchema } from '$lib/gen/guildhall/v1/common_pb';
  import {
    GetMyLedgerRequestSchema,
    GetTeamLedgerRequestSchema,
    LedgerService,
    type MemberLedger
  } from '$lib/gen/guildhall/v1/ledger_pb';
  import {
    GetPrivacyNoticeRequestSchema,
    type GetPrivacyNoticeResponse
  } from '$lib/gen/guildhall/v1/privacy_pb';
  import {
    GetSettingsRequestSchema,
    SettingScope,
    SettingsService
  } from '$lib/gen/guildhall/v1/settings_pb';
  import { localeStore, tStore } from '$lib/l10n';
  import { parseGuildError } from '$lib/net';
  import { authStore, type AuthStore } from '$lib/state';
  import Icon from '$lib/components/Icon.svelte';
  import ReadOnlyDesktopBanner from './ReadOnlyDesktopBanner.svelte';
  import WhatIsRecordedCard from './WhatIsRecordedCard.svelte';
  import { p2p3CopyOf } from './copyP2P3';
  import { formatBudgetCap, formatCostMicro } from './format';
  import { formatActiveMinutes, formatTokenCount, parseBoolSetting } from './p2p3Helpers';
  import './styles.css';

  export interface LedgerPageData {
    readonly myLedger: MemberLedger | null;
    readonly teamLedgers?: readonly MemberLedger[];
    readonly activeTimeEnabled?: boolean;
    readonly privacyNotice?: GetPrivacyNoticeResponse | null;
    readonly promptRetentionDays?: number;
    readonly budgets?: readonly Budget[];
  }

  export interface LedgerPageApi {
    loadLedger: (rangeDays: number) => Promise<LedgerPageData>;
  }

  interface Props {
    initialTab?: 'mine' | 'team';
    auth?: AuthStore;
    initialData?: LedgerPageData;
    api?: LedgerPageApi;
  }

  let { initialTab = 'mine', auth = authStore, initialData, api }: Props = $props();

  let locale = $derived($localeStore);
  let t = $derived($tStore);

  let activeTab = $state<'mine' | 'team'>('mine');
  let rangeDays = $state(14);
  let myLedger = $state<MemberLedger | null>(null);
  let teamLedgers = $state<readonly MemberLedger[]>([]);
  // V6 Q17 / WP-185: active-time view is ON by default.
  let activeTimeEnabled = $state(true);
  let privacyNotice = $state<GetPrivacyNoticeResponse | null>(null);
  let promptRetentionDays = $state(180);
  let budgets = $state<readonly Budget[]>([]);

  let loading = $state(false);
  let errorText = $state('');

  $effect(() => {
    activeTab = initialTab;
  });

  function applyData(d: LedgerPageData): void {
    myLedger = d.myLedger;
    teamLedgers = d.teamLedgers ?? [];
    activeTimeEnabled = d.activeTimeEnabled ?? true;
    privacyNotice = d.privacyNotice ?? null;
    promptRetentionDays = d.promptRetentionDays ?? 180;
    budgets = d.budgets ?? [];
  }

  $effect(() => {
    if (!initialData) return;
    applyData(initialData);
  });

  async function loadLedger(days: number): Promise<void> {
    if (initialData && !api) return;
    loading = true;
    errorText = '';
    try {
      if (api) {
        applyData(await api.loadLedger(days));
      } else {
        const ledgerSvc = auth.guildClient.service(LedgerService);
        const settingsSvc = auth.guildClient.service(SettingsService);
        const to = BigInt(Date.now());
        const from = to - BigInt(days * 24 * 60 * 60 * 1000);
        const time = create(TimeRangeSchema, { from, to });

        const [myRes, teamRes, privRes, setRes] = await Promise.allSettled([
          ledgerSvc.getMyLedger(create(GetMyLedgerRequestSchema, { time })),
          ledgerSvc.getTeamLedger(create(GetTeamLedgerRequestSchema, { time })),
          auth.guildClient.me.getPrivacyNotice(create(GetPrivacyNoticeRequestSchema, {})),
          settingsSvc.getSettings(
            create(GetSettingsRequestSchema, {
              scope: SettingScope.HUB,
              keys: ['privacy.active_time.enabled', 'privacy.prompt_retention_days']
            })
          )
        ]);

        if (myRes.status === 'fulfilled') {
          myLedger = myRes.value.ledger ?? null;
        } else {
          errorText = parseGuildError(myRes.reason).message;
        }
        if (teamRes.status === 'fulfilled') {
          teamLedgers = teamRes.value.members;
        }
        if (privRes.status === 'fulfilled') {
          privacyNotice = privRes.value;
        }
        if (setRes.status === 'fulfilled') {
          const activeSetting = setRes.value.settings.find(
            (s) => s.key === 'privacy.active_time.enabled'
          );
          activeTimeEnabled = parseBoolSetting(activeSetting?.valueJson, true);
          const retSetting = setRes.value.settings.find(
            (s) => s.key === 'privacy.prompt_retention_days'
          );
          if (retSetting?.valueJson) {
            const parsedDays = Number(retSetting.valueJson);
            if (Number.isFinite(parsedDays) && parsedDays > 0) {
              promptRetentionDays = parsedDays;
            }
          }
        } else {
          activeTimeEnabled = true;
        }

        // Optional admin budget list (lazy import keeps shell & route chunk lean).
        try {
          const { AdminService, ListBudgetsRequestSchema } = await import(
            '$lib/gen/guildhall/v1/admin_pb'
          );
          const adminSvc = auth.guildClient.service(AdminService);
          const bRes = await adminSvc.listBudgets(create(ListBudgetsRequestSchema, {}));
          budgets = bRes.budgets;
        } catch {
          budgets = [];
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
      void loadLedger(rangeDays);
    }
  });

  function selectRange(days: number): void {
    rangeDays = days;
    void loadLedger(days);
  }

  let myDays = $derived(myLedger?.days ?? []);
  let totalPrompts = $derived(myDays.reduce((acc, d) => acc + d.prompts, 0));
  let totalTurns = $derived(myDays.reduce((acc, d) => acc + d.turns, 0));
  let totalTokensIn = $derived(myDays.reduce((acc, d) => acc + d.tokensIn, 0n));
  let totalTokensOut = $derived(myDays.reduce((acc, d) => acc + d.tokensOut, 0n));

  // Primary budget cap: null/unset ALWAYS resolves to "Unlimited" / "不限" (R50, Q6).
  let primaryBudgetCap = $derived.by(() => {
    const activeCap = budgets.find((b) => b.capMicro !== undefined && b.capMicro > 0n);
    return activeCap?.capMicro ?? null;
  });
</script>

<section class="gh-page" aria-labelledby="p24-title" data-testid="page-p24-ledger">
  <header class="gh-page-header">
    <div class="gh-page-title-group">
      <Icon name="ledger" size="lg" />
      <div>
        <h1 id="p24-title" class="gh-page-title">{t('ledger.title')}</h1>
        <p class="gh-page-subtitle">{p2p3CopyOf(locale, 'ledgerSubtitle')}</p>
      </div>
    </div>

    <div class="gh-row">
      {#each [7, 14, 30] as d (d)}
        <button
          type="button"
          class="gh-btn gh-btn--sm {rangeDays === d ? 'gh-btn--primary' : ''}"
          onclick={() => selectRange(d)}
          data-testid={`ledger-range-${d}d`}
        >
          {d === 7
            ? p2p3CopyOf(locale, 'ledgerRange7d')
            : d === 14
              ? p2p3CopyOf(locale, 'ledgerRange14d')
              : p2p3CopyOf(locale, 'ledgerRange30d')}
        </button>
      {/each}
    </div>
  </header>

  <ReadOnlyDesktopBanner
    desktopUrl="guildhall://ledger"
    hint={p2p3CopyOf(locale, 'ledgerExportDesktopHint')}
  />

  {#if errorText}
    <div class="gh-card gh-card--critical" role="alert">{errorText}</div>
  {/if}

  <!-- Summary KPIs -->
  <div class="gh-grid gh-grid--auto" data-testid="ledger-summary-grid">
    <div class="gh-card gh-card--tinted" data-testid="ledger-active-time-card">
      <span class="gh-meta">{t('ledger.activeTime')}</span>
      {#if activeTimeEnabled}
        <strong class="gh-stat-value" data-testid="ledger-active-time-value">
          {formatActiveMinutes(myLedger?.totalActiveMinutes ?? 0, locale)}
        </strong>
      {:else}
        <strong class="gh-meta" data-testid="active-time-disabled-notice">
          {p2p3CopyOf(locale, 'activeTimeNotRecorded')}
        </strong>
      {/if}
    </div>

    <div class="gh-card gh-card--tinted">
      <span class="gh-meta">{p2p3CopyOf(locale, 'ledgerTotalSpend')}</span>
      <strong class="gh-stat-value" data-testid="ledger-spend-value">
        {t('ledger.spendThisMonth', { amount: formatCostMicro(myLedger?.totalCostMicro ?? 0n) })}
      </strong>
    </div>

    <div class="gh-card gh-card--tinted" data-testid="ledger-budget-card">
      <span class="gh-meta">{p2p3CopyOf(locale, 'ledgerBudgetLabel')}</span>
      <strong class="gh-stat-value" data-testid="ledger-budget-value">
        {formatBudgetCap(primaryBudgetCap, locale)}
      </strong>
    </div>

    <div class="gh-card gh-card--tinted">
      <span class="gh-meta">{p2p3CopyOf(locale, 'ledgerPromptsTurnsLabel')}</span>
      <strong class="gh-stat-value">{totalPrompts} / {totalTurns}</strong>
    </div>

    <div class="gh-card gh-card--tinted">
      <span class="gh-meta">{p2p3CopyOf(locale, 'ledgerTokensLabel')}</span>
      <strong class="gh-stat-value">
        {formatTokenCount(totalTokensIn)} / {formatTokenCount(totalTokensOut)}
      </strong>
    </div>
  </div>

  <!-- My activity vs Team overview tabs -->
  <div class="gh-card">
    <div class="gh-tabs" role="tablist">
      <button
        type="button"
        role="tab"
        aria-selected={activeTab === 'mine'}
        class="gh-tab"
        class:gh-tab--active={activeTab === 'mine'}
        onclick={() => (activeTab = 'mine')}
        data-testid="ledger-tab-mine"
      >
        {t('ledger.myView')}
      </button>
      <button
        type="button"
        role="tab"
        aria-selected={activeTab === 'team'}
        class="gh-tab"
        class:gh-tab--active={activeTab === 'team'}
        onclick={() => (activeTab = 'team')}
        data-testid="ledger-tab-team"
      >
        {t('ledger.teamView')}
      </button>
    </div>

    {#if loading && myDays.length === 0 && teamLedgers.length === 0}
      <div class="gh-empty">{t('common.loading')}</div>
    {:else if activeTab === 'mine'}
      <h2 class="gh-section-heading">{p2p3CopyOf(locale, 'ledgerDailyBreakdown')}</h2>
      {#if myDays.length === 0}
        <div class="gh-empty">{p2p3CopyOf(locale, 'ledgerNoDays')}</div>
      {:else}
        <div class="gh-stack">
          {#each myDays as day (day.date)}
            <div class="gh-row gh-row--between gh-ledger-row" data-testid="ledger-day-row">
              <strong class="gh-mono">{day.date}</strong>
              <div class="gh-row">
                {#if activeTimeEnabled}
                  <span class="gh-chip gh-chip--brand" data-testid="ledger-day-active-time">
                    {formatActiveMinutes(day.activeMinutes, locale)}
                  </span>
                {/if}
                <span class="gh-chip">{p2p3CopyOf(locale, 'teamColPrompts')}: {day.prompts}</span>
                <span class="gh-chip">{p2p3CopyOf(locale, 'teamColTurns')}: {day.turns}</span>
                <span class="gh-chip gh-chip--info">
                  {p2p3CopyOf(locale, 'ledgerColTokens')}:
                  {formatTokenCount(day.tokensIn)}/{formatTokenCount(day.tokensOut)}
                </span>
                <span class="gh-meta">{formatCostMicro(day.costMicro)}</span>
              </div>
            </div>
          {/each}
        </div>
      {/if}
    {:else}
      <h2 class="gh-section-heading">{p2p3CopyOf(locale, 'ledgerTeamMembers')}</h2>
      {#if teamLedgers.length === 0}
        <div class="gh-empty">{p2p3CopyOf(locale, 'ledgerNoTeamData')}</div>
      {:else}
        <div class="gh-stack">
          {#each teamLedgers as ml (ml.member?.memberId || ml.totalActiveMinutes)}
            <div class="gh-row gh-row--between gh-ledger-row" data-testid="ledger-team-row">
              <strong>{ml.member?.name || ml.member?.memberId}</strong>
              <div class="gh-row">
                {#if activeTimeEnabled}
                  <span class="gh-chip gh-chip--brand">
                    {formatActiveMinutes(ml.totalActiveMinutes, locale)}
                  </span>
                {:else}
                  <span class="gh-meta">{p2p3CopyOf(locale, 'activeTimeNotRecorded')}</span>
                {/if}
                <span class="gh-meta">{formatCostMicro(ml.totalCostMicro)}</span>
              </div>
            </div>
          {/each}
        </div>
      {/if}
    {/if}
  </div>

  <!-- Permanent V6 "What is recorded / never recorded" card (R38, WP-185, WP-222; NO Q17 banner!) -->
  <WhatIsRecordedCard {privacyNotice} {promptRetentionDays} />
</section>

<style>
  .gh-stat-value {
    font-size: var(--gh-type-headline-size);
    line-height: var(--gh-type-headline-line-height);
    color: var(--gh-color-text-primary);
  }

  .gh-ledger-row {
    padding: var(--gh-space-s2) var(--gh-space-s3);
    border-radius: var(--gh-radius-button);
    border: 1px solid var(--gh-color-border-default);
    background: var(--gh-color-surface-primary);
  }
</style>
