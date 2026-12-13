<script lang="ts">
  // P20 Admin · Audit log — H5 read-only view (Level R) (Dev Plan §11.1, §14.1, WP-162).
  // Filterable, tamper-evident audit event viewer. Export is disabled with
  // "Continue in the desktop app" / "请在桌面端继续". Zero delete or disable controls exist.

  import { create } from '@bufbuild/protobuf';
  import { onMount } from 'svelte';
  import {
    AdminService,
    QueryAuditRequestSchema,
    type AuditRecord
  } from '$lib/gen/guildhall/v1/admin_pb';
  import { ClientKind } from '$lib/gen/guildhall/v1/common_pb';
  import { localeStore, tStore } from '$lib/l10n';
  import { parseGuildError } from '$lib/net';
  import { authStore, type AuthStore } from '$lib/state';
  import Icon from '$lib/components/Icon.svelte';
  import ReadOnlyDesktopBanner from './ReadOnlyDesktopBanner.svelte';
  import { copyOf } from './copy';
  import { formatDateTime } from './format';
  import './styles.css';

  export interface AdminAuditData {
    readonly records: readonly AuditRecord[];
    readonly chainVerified: boolean;
  }

  export interface AdminAuditApi {
    queryAudit: (filters: { actor: string; action: string; target: string }) => Promise<AdminAuditData>;
  }

  interface Props {
    initialActor?: string;
    initialAction?: string;
    auth?: AuthStore;
    initialData?: AdminAuditData;
    api?: AdminAuditApi;
  }

  let {
    initialActor = '',
    initialAction = '',
    auth = authStore,
    initialData,
    api
  }: Props = $props();

  let authState = $derived($auth);
  let locale = $derived($localeStore);
  let t = $derived($tStore);

  let records = $state<readonly AuditRecord[]>([]);
  let chainVerified = $state(true);
  let actorFilter = $state('');
  let actionFilter = $state('');
  let targetFilter = $state('');
  let searchQuery = $state('');
  let loading = $state(false);
  let errorText = $state('');

  $effect(() => {
    actorFilter = initialActor;
    actionFilter = initialAction;
  });

  $effect(() => {
    if (!initialData) return;
    records = initialData.records;
    chainVerified = initialData.chainVerified;
  });

  async function loadAudit(): Promise<void> {
    if (initialData && !api) return;
    loading = true;
    errorText = '';
    try {
      if (api) {
        const res = await api.queryAudit({
          actor: actorFilter.trim(),
          action: actionFilter.trim(),
          target: targetFilter.trim()
        });
        records = res.records;
        chainVerified = res.chainVerified;
      } else {
        const adminSvc = auth.guildClient.service(AdminService);
        const res = await adminSvc.queryAudit(
          create(QueryAuditRequestSchema, {
            actor: actorFilter.trim(),
            action: actionFilter.trim() ? [actionFilter.trim()] : [],
            target: targetFilter.trim(),
            pageSize: 100
          })
        );
        records = res.records;
        chainVerified = res.chainVerified;
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      loading = false;
    }
  }

  onMount(() => {
    if (!initialData) {
      void loadAudit();
    }
  });

  let filteredRecords = $derived.by(() => {
    const actor = actorFilter.trim().toLowerCase();
    const action = actionFilter.trim().toLowerCase();
    const target = targetFilter.trim().toLowerCase();
    const q = searchQuery.trim().toLowerCase();
    return records.filter((rec) => {
      if (actor && !rec.actor.toLowerCase().includes(actor)) return false;
      if (action && !rec.action.toLowerCase().includes(action)) return false;
      if (target && !rec.target.toLowerCase().includes(target)) return false;
      if (q) {
        const hay = `${rec.actor} ${rec.action} ${rec.target} ${rec.detailsJson}`.toLowerCase();
        if (!hay.includes(q)) return false;
      }
      return true;
    });
  });

  function clientKindLabel(kind: ClientKind): string {
    switch (kind) {
      case ClientKind.MACOS:
        return 'macos';
      case ClientKind.WINDOWS:
        return 'windows';
      case ClientKind.IOS:
        return 'ios';
      case ClientKind.IPADOS:
        return 'ipados';
      case ClientKind.ANDROID:
        return 'android';
      case ClientKind.H5:
        return 'h5';
      case ClientKind.GUILDCTL:
        return 'guildctl';
      case ClientKind.TVOS:
        return 'tvos';
      case ClientKind.WEB_WALL:
        return 'web_wall';
      default:
        return 'hub';
    }
  }

  let clock24h = $derived(authState.me?.clock24h ?? true);
</script>

<section class="gh-page gh-page--wide" aria-labelledby="p20-title" data-testid="page-p20-audit">
  <header class="gh-page-header">
    <div class="gh-page-title-group">
      <Icon name="admin" size="lg" />
      <div>
        <h1 id="p20-title" class="gh-page-title">{t('audit.title')}</h1>
        <p class="gh-page-subtitle">{copyOf(locale, 'adminAuditSubtitle')}</p>
      </div>
    </div>

    <div class="gh-row">
      <span
        class="gh-chip {chainVerified ? 'gh-chip--success' : 'gh-chip--critical'}"
        data-testid="p20-chain-status"
      >
        {chainVerified ? t('audit.verify.ok') : t('audit.verify.failed', { seq: 0 })}
      </span>
      <button type="button" class="gh-btn gh-btn--sm" onclick={loadAudit}>
        {t('common.refresh')}
      </button>
      <button
        type="button"
        class="gh-btn gh-btn--sm"
        disabled
        title={copyOf(locale, 'continueInDesktopApp')}
        data-testid="p20-export-disabled"
      >
        {copyOf(locale, 'auditExportDisabled')}
      </button>
    </div>
  </header>

  <ReadOnlyDesktopBanner
    hint={copyOf(locale, 'auditImmutableNote')}
    desktopUrl="guildhall://admin/audit"
  />

  <section class="gh-card" aria-label={copyOf(locale, 'filter')}>
    <div class="p20-filters">
      <input
        type="search"
        class="gh-input"
        placeholder={t('audit.filter.actor')}
        bind:value={actorFilter}
        data-testid="p20-filter-actor"
      />
      <input
        type="search"
        class="gh-input"
        placeholder={t('audit.filter.action')}
        bind:value={actionFilter}
        data-testid="p20-filter-action"
      />
      <input
        type="search"
        class="gh-input"
        placeholder={copyOf(locale, 'auditFilterTarget')}
        bind:value={targetFilter}
        data-testid="p20-filter-target"
      />
      <input
        type="search"
        class="gh-input"
        placeholder={copyOf(locale, 'auditSearchPlaceholder')}
        bind:value={searchQuery}
        data-testid="p20-filter-search"
      />
    </div>
  </section>

  {#if errorText}
    <div class="gh-card gh-card--critical" role="alert">{errorText}</div>
  {/if}

  {#if loading && records.length === 0}
    <div class="gh-empty">{t('common.loading')}</div>
  {:else if filteredRecords.length === 0}
    <div class="gh-empty">{t('audit.empty')}</div>
  {:else}
    <div class="gh-stack">
      {#each filteredRecords as rec (rec.seq)}
        <article class="gh-card" data-testid="p20-audit-row">
          <div class="gh-row gh-row--between">
            <div class="gh-row">
              <span class="gh-mono gh-meta">{copyOf(locale, 'auditSeqLabel')} #{Number(rec.seq)}</span>
              <strong class="gh-mono">{rec.action}</strong>
              <span class="gh-chip">{copyOf(locale, 'auditClientLabel')}: {clientKindLabel(rec.clientKind)}</span>
            </div>
            <span class="gh-meta">{formatDateTime(rec.at, locale, clock24h)}</span>
          </div>

          <div class="gh-row gh-meta">
            <span>{t('audit.filter.actor')}: <span class="gh-mono">{rec.actor}</span></span>
            <span>{copyOf(locale, 'auditFilterTarget')}: <span class="gh-mono">{rec.target}</span></span>
            {#if rec.deviceId}
              <span class="gh-mono">{rec.deviceId}</span>
            {/if}
          </div>

          {#if rec.detailsJson && rec.detailsJson !== '{}'}
            <pre class="p20-details gh-mono">{rec.detailsJson}</pre>
          {/if}
        </article>
      {/each}
    </div>
  {/if}
</section>

<style>
  .p20-filters {
    display: grid;
    grid-template-columns: 1fr;
    gap: var(--gh-space-s2);
  }

  @media (min-width: 768px) {
    .p20-filters {
      grid-template-columns: repeat(4, minmax(0, 1fr));
    }
  }

  .p20-details {
    margin: 0;
    padding: var(--gh-space-s2) var(--gh-space-s3);
    border-radius: var(--gh-radius-input);
    background: var(--gh-color-surface-secondary);
    border: 1px solid var(--gh-color-border-subtle);
    overflow-x: auto;
    white-space: pre-wrap;
    word-break: break-word;
  }
</style>
