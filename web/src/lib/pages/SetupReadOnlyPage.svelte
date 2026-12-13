<script lang="ts">
  // P28 First-run setup — H5 desktop-only message + read-only 13-step checklist (V6 / R35 / WP-162 / WP-197).
  // Displays exact V6 message:
  //   en:      "Setup runs on a Mac or Windows computer."
  //   zh-Hans: "初始设置需在 Mac 或 Windows 电脑上进行。"
  // Alongside the read-only checklist of steps 1–13. Zero write or CompleteStep controls exist.

  import { create } from '@bufbuild/protobuf';
  import { onMount } from 'svelte';
  import {
    GetSetupStateRequestSchema,
    SetupService,
    SetupStepStatus,
    type SetupStep
  } from '$lib/gen/guildhall/v1/setup_pb';
  import { localeStore, tStore } from '$lib/l10n';
  import { parseGuildError } from '$lib/net';
  import { authStore, type AuthStore } from '$lib/state';
  import Icon from '$lib/components/Icon.svelte';
  import ReadOnlyDesktopBanner from './ReadOnlyDesktopBanner.svelte';
  import { copyOf } from './copy';
  import { formatDateTime } from './format';
  import './styles.css';

  export interface SetupReadOnlyData {
    readonly steps: readonly SetupStep[];
    readonly complete: boolean;
  }

  export interface SetupReadOnlyApi {
    getSetupState: () => Promise<SetupReadOnlyData>;
  }

  interface Props {
    auth?: AuthStore;
    initialData?: SetupReadOnlyData;
    api?: SetupReadOnlyApi;
  }

  let { auth = authStore, initialData, api }: Props = $props();

  let authState = $derived($auth);
  let locale = $derived($localeStore);
  let t = $derived($tStore);

  type SetupStepLabelKey =
    | 'setup.step.organization'
    | 'setup.step.hubProfile'
    | 'setup.step.providers'
    | 'setup.step.toolchains'
    | 'setup.step.cleanup'
    | 'setup.step.roles'
    | 'setup.step.buildNode'
    | 'setup.step.archive'
    | 'setup.step.backup'
    | 'setup.step.devAccounts'
    | 'setup.step.ups'
    | 'setup.step.privacy'
    | 'setup.step.budgets';

  interface CanonicalStepDef {
    readonly index: number;
    readonly key: string;
    readonly labelKey: SetupStepLabelKey;
    readonly skippable: boolean;
  }

  const CANONICAL_STEPS: readonly CanonicalStepDef[] = [
    { index: 1, key: 'organization', labelKey: 'setup.step.organization', skippable: false },
    { index: 2, key: 'hub_profile', labelKey: 'setup.step.hubProfile', skippable: false },
    { index: 3, key: 'provider_accounts', labelKey: 'setup.step.providers', skippable: false },
    { index: 4, key: 'toolchains', labelKey: 'setup.step.toolchains', skippable: false },
    { index: 5, key: 'cleanup_policy', labelKey: 'setup.step.cleanup', skippable: false },
    { index: 6, key: 'roles_on_duty', labelKey: 'setup.step.roles', skippable: false },
    { index: 7, key: 'build_node', labelKey: 'setup.step.buildNode', skippable: true },
    { index: 8, key: 'archive_remote', labelKey: 'setup.step.archive', skippable: false },
    { index: 9, key: 'backup_target', labelKey: 'setup.step.backup', skippable: false },
    { index: 10, key: 'developer_accounts', labelKey: 'setup.step.devAccounts', skippable: true },
    { index: 11, key: 'ups', labelKey: 'setup.step.ups', skippable: true },
    { index: 12, key: 'privacy_diagnostics', labelKey: 'setup.step.privacy', skippable: false },
    { index: 13, key: 'budgets', labelKey: 'setup.step.budgets', skippable: true }
  ];

  let remoteSteps = $state<readonly SetupStep[]>([]);
  let complete = $state(false);
  let loading = $state(false);
  let errorText = $state('');

  $effect(() => {
    if (!initialData) return;
    remoteSteps = initialData.steps;
    complete = initialData.complete;
  });

  async function loadSetupState(): Promise<void> {
    if (initialData && !api) return;
    loading = true;
    errorText = '';
    try {
      if (api) {
        const res = await api.getSetupState();
        remoteSteps = res.steps;
        complete = res.complete;
      } else {
        const setupSvc = auth.guildClient.service(SetupService);
        const res = await setupSvc.getSetupState(create(GetSetupStateRequestSchema, {}));
        remoteSteps = res.steps;
        complete = res.complete;
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      loading = false;
    }
  }

  onMount(() => {
    if (!initialData) {
      void loadSetupState();
    }
  });

  interface DisplayStep {
    readonly index: number;
    readonly key: string;
    readonly title: string;
    readonly status: SetupStepStatus;
    readonly skippable: boolean;
    readonly completedBy: string;
    readonly completedAt: number | null;
    readonly facts: ReadonlyArray<readonly [string, string]>;
  }

  let mergedSteps = $derived.by((): readonly DisplayStep[] => {
    const byKey = new Map<string, SetupStep>();
    const byIndex = new Map<number, SetupStep>();
    for (const st of remoteSteps) {
      if (st.key) byKey.set(st.key, st);
      if (st.index > 0) byIndex.set(st.index, st);
    }

    return CANONICAL_STEPS.map((def) => {
      const matched = byKey.get(def.key) ?? byIndex.get(def.index);
      const factsEntries = matched ? Object.entries(matched.facts) : [];
      return {
        index: def.index,
        key: def.key,
        title: t(def.labelKey),
        status: matched?.status ?? SetupStepStatus.TODO,
        skippable: matched?.skippable ?? def.skippable,
        completedBy: matched?.completedBy?.name || matched?.completedBy?.memberId || '',
        completedAt: matched?.completedAt ? Number(matched.completedAt) : null,
        facts: factsEntries
      };
    });
  });

  let completedCount = $derived(
    mergedSteps.filter((s) => s.status === SetupStepStatus.DONE || s.status === SetupStepStatus.SKIPPED).length
  );

  function statusLabel(st: SetupStepStatus): string {
    switch (st) {
      case SetupStepStatus.DONE:
        return t('setup.state.passed');
      case SetupStepStatus.SKIPPED:
        return t('setup.state.skipped');
      case SetupStepStatus.FAILED:
        return t('setup.state.failed');
      default:
        return t('setup.state.notStarted');
    }
  }

  function statusChip(st: SetupStepStatus): string {
    if (st === SetupStepStatus.DONE) return 'gh-chip--success';
    if (st === SetupStepStatus.FAILED) return 'gh-chip--critical';
    if (st === SetupStepStatus.SKIPPED) return 'gh-chip--info';
    return '';
  }

  let clock24h = $derived(authState.me?.clock24h ?? true);
</script>

<section class="gh-page" aria-labelledby="p28-title" data-testid="page-p28-setup">
  <header class="gh-page-header">
    <div class="gh-page-title-group">
      <Icon name="settings" size="lg" />
      <div>
        <h1 id="p28-title" class="gh-page-title">{t('page.p28.title')}</h1>
        <p class="gh-page-subtitle" data-testid="p28-desktop-only-message">
          {copyOf(locale, 'setupDesktopOnlyExact')}
        </p>
      </div>
    </div>

    <button type="button" class="gh-btn gh-btn--sm" onclick={loadSetupState}>
      {t('common.refresh')}
    </button>
  </header>

  <section class="gh-card gh-card--warning" role="note" data-testid="p28-desktop-only-card">
    <div class="gh-row">
      <Icon name="hub-status" size="md" />
      <strong>{copyOf(locale, 'setupDesktopOnlyExact')}</strong>
    </div>
    <p class="gh-meta p28-note">
      {complete ? copyOf(locale, 'setupCompleteBanner') : copyOf(locale, 'setupIncompleteBanner')}
    </p>
  </section>

  <ReadOnlyDesktopBanner desktopUrl="guildhall://setup" />

  {#if errorText}
    <div class="gh-card gh-card--critical" role="alert">{errorText}</div>
  {/if}

  <section class="gh-card" aria-labelledby="p28-checklist-heading">
    <div class="gh-row gh-row--between">
      <h2 id="p28-checklist-heading" class="gh-section-heading">
        {copyOf(locale, 'setupProgressHeading')}
      </h2>
      <span class="gh-chip {complete ? 'gh-chip--success' : 'gh-chip--brand'}" data-testid="p28-progress-chip">
        {completedCount} / {mergedSteps.length} {copyOf(locale, 'setupProgressSummary')}
      </span>
    </div>

    {#if loading && remoteSteps.length === 0}
      <div class="gh-empty">{t('common.loading')}</div>
    {:else}
      <ol class="p28-list">
        {#each mergedSteps as step (step.key)}
          <li class="p28-step" data-testid="p28-step-row" data-step-key={step.key}>
            <div class="gh-row gh-row--between">
              <div class="gh-row">
                <span class="gh-mono gh-meta">{step.index}.</span>
                <strong>{step.title}</strong>
                {#if step.skippable}
                  <span class="gh-chip">{copyOf(locale, 'setupSkippableTag')}</span>
                {/if}
              </div>
              <span class="gh-chip {statusChip(step.status)}">{statusLabel(step.status)}</span>
            </div>

            {#if step.completedBy || step.completedAt}
              <div class="gh-row gh-meta">
                {#if step.completedBy}
                  <span>{step.completedBy}</span>
                {/if}
                {#if step.completedAt}
                  <span>{formatDateTime(step.completedAt, locale, clock24h)}</span>
                {/if}
              </div>
            {/if}

            {#if step.facts.length > 0}
              <div class="gh-row gh-meta">
                {#each step.facts as [k, v] (k)}
                  <span class="gh-chip">{k}: {v}</span>
                {/each}
              </div>
            {/if}
          </li>
        {/each}
      </ol>
    {/if}
  </section>
</section>

<style>
  .p28-note {
    margin: 0;
  }

  .p28-list {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s2);
  }

  .p28-step {
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s1);
    padding: var(--gh-space-s3);
    border-radius: var(--gh-radius-card);
    border: 1px solid var(--gh-color-border-subtle);
    background: var(--gh-color-surface-secondary);
  }
</style>
