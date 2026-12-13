<script lang="ts">
  // P17 Settings (Dev Plan §11.1, §14.1, R22, R34, R38, R39, R44, R45, WP-185, WP-186).
  // - Language (`en` / `zh-Hans`, never `zh-CN`), Appearance (`system` / `light` / `dark`), 24h clock
  // - Active signed-in devices list with Revoke
  // - V6 Privacy and diagnostics section:
  //     * Permanent "What is recorded / never recorded" card + bilingual privacy notice viewer
  //     * `me.crash_reports` toggle (default ON) with opt-out explanation & admin-off state
  //     * "My diagnostics" list of member's own crash reports with single Delete & Delete all
  // - Role-gated read-only Signing link card (`release_manager`, `admin`, `super_admin`, or owner)

  import { create } from '@bufbuild/protobuf';
  import { onMount } from 'svelte';
  import {
    ListDevicesRequestSchema,
    RevokeDeviceRequestSchema,
    type Device
  } from '$lib/gen/guildhall/v1/auth_pb';
  import { ClientKind, Role } from '$lib/gen/guildhall/v1/common_pb';
  import {
    DeleteAllMyDiagnosticsRequestSchema,
    DeleteMyDiagnosticRequestSchema,
    ListMyDiagnosticsRequestSchema,
    SetMyCrashReportingRequestSchema,
    type ClientError
  } from '$lib/gen/guildhall/v1/diagnostics_pb';
  import { UpdateProfileRequestSchema } from '$lib/gen/guildhall/v1/me_pb';
  import {
    GetPrivacyNoticeRequestSchema,
    type GetPrivacyNoticeResponse
  } from '$lib/gen/guildhall/v1/privacy_pb';
  import { formatShortDate, localeStore, tStore, type Locale } from '$lib/l10n';
  import { createIdempotencyKey, parseGuildError } from '$lib/net';
  import { authStore, type AuthStore } from '$lib/state';
  import { themeStore, type ThemePreference } from '$lib/tokens';
  import Icon from '$lib/components/Icon.svelte';
  import { copyOf } from './copy';
  import { formatDateTime } from './format';
  import './styles.css';

  export interface SigningSummaryCardData {
    readonly nextExpiryItem?: string;
    readonly nextExpiryDate?: number | null;
    readonly windowsProviderLabel: string;
  }

  export interface SettingsPageData {
    readonly devices: readonly Device[];
    readonly privacyNotice: GetPrivacyNoticeResponse | null;
    readonly crashReportsEnabled: boolean;
    readonly crashReportsAdminEnabled: boolean;
    readonly diagnostics: readonly ClientError[];
    readonly diagnosticsRetentionDays?: number;
    readonly promptRetentionDays?: number;
    readonly signingSummary?: SigningSummaryCardData | null;
    readonly canViewSigningCard?: boolean;
  }

  export interface SettingsPageApi {
    listDevices?: () => Promise<readonly Device[]>;
    revokeDevice?: (deviceId: string) => Promise<void>;
    getPrivacyNotice?: () => Promise<GetPrivacyNoticeResponse>;
    setMyCrashReporting?: (enabled: boolean) => Promise<{ enabled: boolean; adminEnabled: boolean }>;
    listMyDiagnostics?: () => Promise<{ reports: readonly ClientError[]; retentionDays: number }>;
    deleteMyDiagnostic?: (id: string) => Promise<void>;
    deleteAllMyDiagnostics?: () => Promise<number>;
    updateLanguage?: (lang: Locale) => Promise<void>;
  }

  interface Props {
    auth?: AuthStore;
    initialData?: SettingsPageData;
    api?: SettingsPageApi;
    baseHref?: string;
  }

  let { auth = authStore, initialData, api, baseHref = '' }: Props = $props();

  let authState = $derived($auth);
  let locale = $derived($localeStore);
  let theme = $derived($themeStore);
  let t = $derived($tStore);

  let devices = $state<readonly Device[]>([]);
  let privacyNotice = $state<GetPrivacyNoticeResponse | null>(null);
  let crashReportsEnabled = $state(true);
  let crashReportsAdminEnabled = $state(true);
  let diagnostics = $state<readonly ClientError[]>([]);
  let diagnosticsRetentionDays = $state(90);
  let promptRetentionDays = $state(180);
  let signingSummary = $state<SigningSummaryCardData | null>(null);
  let overrideCanViewSigning = $state<boolean | undefined>(undefined);

  let showFullNotice = $state(false);
  let showOtherNoticeLang = $state(false);
  let expandedReportId = $state('');
  let confirmDeleteAll = $state(false);
  let loading = $state(false);
  let busyKey = $state('');
  let errorText = $state('');

  $effect(() => {
    if (!initialData) return;
    devices = initialData.devices;
    privacyNotice = initialData.privacyNotice;
    crashReportsEnabled = initialData.crashReportsEnabled;
    crashReportsAdminEnabled = initialData.crashReportsAdminEnabled;
    diagnostics = initialData.diagnostics;
    diagnosticsRetentionDays = initialData.diagnosticsRetentionDays ?? 90;
    promptRetentionDays = initialData.promptRetentionDays ?? 180;
    signingSummary = initialData.signingSummary ?? null;
    overrideCanViewSigning = initialData.canViewSigningCard;
  });

  let canViewSigningCard = $derived.by(() => {
    if (overrideCanViewSigning !== undefined) return overrideCanViewSigning;
    const me = authState.me;
    if (!me) return false;
    if (me.isOwner) return true;
    return me.roles.some(
      (r) =>
        r.role === Role.RELEASE_MANAGER ||
        r.role === Role.ADMIN ||
        r.role === Role.SUPER_ADMIN
    );
  });

  async function loadSettings(): Promise<void> {
    if (initialData && !api) return;
    loading = true;
    errorText = '';
    try {
      const [devList, privResp, diagResp] = await Promise.all([
        api?.listDevices
          ? api.listDevices()
          : auth.guildClient.auth
              .listDevices(create(ListDevicesRequestSchema, {}))
              .then((r) => r.devices),
        api?.getPrivacyNotice
          ? api.getPrivacyNotice()
          : auth.guildClient.me.getPrivacyNotice(create(GetPrivacyNoticeRequestSchema, {})),
        api?.listMyDiagnostics
          ? api.listMyDiagnostics()
          : auth.guildClient.me
              .listMyDiagnostics(create(ListMyDiagnosticsRequestSchema, {}))
              .then((r) => ({ reports: r.reports, retentionDays: r.retentionDays || 90 }))
      ]);
      devices = devList;
      privacyNotice = privResp;
      diagnostics = diagResp.reports;
      diagnosticsRetentionDays = diagResp.retentionDays || 90;
      if (authState.me && !initialData) {
        crashReportsEnabled = authState.me.crashReports;
        crashReportsAdminEnabled = authState.me.crashReportsAdminEnabled;
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      loading = false;
    }
  }

  onMount(() => {
    if (!initialData) {
      void loadSettings();
    }
  });

  async function handleLocaleSelect(ev: Event): Promise<void> {
    const next = (ev.currentTarget as HTMLSelectElement).value as Locale;
    localeStore.set(next);
    try {
      if (api?.updateLanguage) {
        await api.updateLanguage(next);
      } else if (authState.session) {
        await auth.guildClient.me.updateProfile(
          create(UpdateProfileRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            language: next
          })
        );
      }
    } catch {
      // Locale already persisted locally.
    }
  }

  function handleThemeSelect(ev: Event): void {
    themeStore.set((ev.currentTarget as HTMLSelectElement).value as ThemePreference);
  }

  async function handleRevokeDevice(deviceId: string): Promise<void> {
    busyKey = `dev:${deviceId}`;
    errorText = '';
    try {
      if (api?.revokeDevice) {
        await api.revokeDevice(deviceId);
      } else {
        await auth.guildClient.auth.revokeDevice(
          create(RevokeDeviceRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            deviceId
          })
        );
      }
      devices = devices.map((d) =>
        d.id === deviceId ? { ...d, revokedAt: BigInt(Date.now()) } : d
      );
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      busyKey = '';
    }
  }

  async function handleCrashToggle(ev: Event): Promise<void> {
    const checked = (ev.currentTarget as HTMLInputElement).checked;
    busyKey = 'crash';
    errorText = '';
    try {
      if (api?.setMyCrashReporting) {
        const res = await api.setMyCrashReporting(checked);
        crashReportsEnabled = res.enabled;
        crashReportsAdminEnabled = res.adminEnabled;
      } else {
        const res = await auth.guildClient.me.setMyCrashReporting(
          create(SetMyCrashReportingRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            enabled: checked
          })
        );
        crashReportsEnabled = res.enabled;
        crashReportsAdminEnabled = res.adminEnabled;
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      busyKey = '';
    }
  }

  async function handleDeleteDiagnostic(id: string): Promise<void> {
    busyKey = `diag:${id}`;
    errorText = '';
    try {
      if (api?.deleteMyDiagnostic) {
        await api.deleteMyDiagnostic(id);
      } else {
        await auth.guildClient.me.deleteMyDiagnostic(
          create(DeleteMyDiagnosticRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            id
          })
        );
      }
      diagnostics = diagnostics.filter((r) => r.id !== id);
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      busyKey = '';
    }
  }

  async function handleDeleteAllDiagnostics(): Promise<void> {
    busyKey = 'diag:all';
    errorText = '';
    try {
      if (api?.deleteAllMyDiagnostics) {
        await api.deleteAllMyDiagnostics();
      } else {
        await auth.guildClient.me.deleteAllMyDiagnostics(
          create(DeleteAllMyDiagnosticsRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            confirm: true
          })
        );
      }
      diagnostics = [];
      confirmDeleteAll = false;
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      busyKey = '';
    }
  }

  let noticeLocale: Locale = $derived(
    showOtherNoticeLang ? (locale === 'en' ? 'zh-Hans' : 'en') : locale
  );
  let noticeBody = $derived.by(() => {
    const n = privacyNotice?.notice;
    if (!n) return '';
    return noticeLocale === 'zh-Hans' ? n.textZh || n.textEn : n.textEn || n.textZh;
  });
</script>

<section class="gh-page" aria-labelledby="p17-title" data-testid="page-p17-settings">
  <header class="gh-page-header">
    <div class="gh-page-title-group">
      <Icon name="settings" size="lg" />
      <h1 id="p17-title" class="gh-page-title">{t('page.p17.title')}</h1>
    </div>
  </header>

  {#if errorText}
    <div class="gh-card gh-card--critical" role="alert">{errorText}</div>
  {/if}

  <!-- Language & Appearance -->
  <section class="gh-card" aria-labelledby="p17-general-heading">
    <h2 id="p17-general-heading" class="gh-section-heading">
      {t('settings.language.title')} & {t('settings.theme.title')}
    </h2>
    <div class="gh-grid gh-grid--2">
      <label class="gh-stack">
        <span class="gh-meta">{t('settings.language.title')}</span>
        <select
          class="gh-select"
          value={locale}
          onchange={handleLocaleSelect}
          data-testid="settings-locale-select"
        >
          <option value="en">{t('settings.language.en')}</option>
          <option value="zh-Hans">{t('settings.language.zhHans')}</option>
        </select>
      </label>

      <label class="gh-stack">
        <span class="gh-meta">{t('settings.theme.title')}</span>
        <select
          class="gh-select"
          value={theme}
          onchange={handleThemeSelect}
          data-testid="settings-theme-select"
        >
          <option value="system">{t('settings.theme.system')}</option>
          <option value="light">{t('settings.theme.light')}</option>
          <option value="dark">{t('settings.theme.dark')}</option>
        </select>
      </label>
    </div>
  </section>

  <!-- Active signed-in devices -->
  <section class="gh-card" aria-labelledby="p17-devices-heading" data-testid="settings-devices">
    <h2 id="p17-devices-heading" class="gh-section-heading">{t('settings.devices.title')}</h2>
    {#if loading && devices.length === 0}
      <p class="gh-meta">{t('common.loading')}</p>
    {:else if devices.length === 0}
      <p class="gh-meta">{copyOf(locale, 'noDevices')}</p>
    {:else}
      <div class="gh-stack">
        {#each devices as dev (dev.id)}
          {@const revoked = dev.revokedAt !== undefined && Number(dev.revokedAt) > 0}
          <div class="gh-row gh-row--between gh-device-row" data-testid="settings-device-row">
            <div class="gh-stack">
              <div class="gh-row">
                <strong>{dev.deviceName || dev.id}</strong>
                <span class="gh-chip">{ClientKind[dev.clientKind]}</span>
                {#if dev.isCurrent}
                  <span class="gh-chip gh-chip--brand">{copyOf(locale, 'currentDevice')}</span>
                {/if}
                {#if revoked}
                  <span class="gh-chip gh-chip--critical">{copyOf(locale, 'revokedDevice')}</span>
                {/if}
              </div>
              <span class="gh-meta">
                v{dev.appVersion}
                {#if dev.lastSeen !== undefined}
                  · {formatDateTime(dev.lastSeen, locale, authState.me?.clock24h ?? true)}
                {/if}
              </span>
            </div>

            {#if !revoked && !dev.isCurrent}
              <button
                type="button"
                class="gh-btn gh-btn--danger gh-btn--sm"
                disabled={busyKey === `dev:${dev.id}`}
                onclick={() => handleRevokeDevice(dev.id)}
                data-testid="revoke-device-btn"
              >
                {t('settings.devices.revoke')}
              </button>
            {/if}
          </div>
        {/each}
      </div>
    {/if}
  </section>

  <!-- V6 Privacy and diagnostics section (WP-185 & WP-186, R38, R39) -->
  <section class="gh-card" aria-labelledby="p17-privacy-heading" data-testid="settings-privacy-section">
    <h2 id="p17-privacy-heading" class="gh-section-heading">
      <span class="gh-row">
        <Icon name="privacy" size="sm" />
        <span>{t('settings.privacy.title')}</span>
      </span>
    </h2>

    <!-- Permanent "What is recorded / never recorded" card (R38) -->
    <article class="gh-card gh-card--tinted" data-testid="settings-what-recorded-card">
      <div class="gh-row gh-row--between">
        <strong>{t('privacy.card.title')}</strong>
        {#if privacyNotice?.notice}
          {#if privacyNotice.ackedAt !== undefined && Number(privacyNotice.ackedAt) > 0}
            <span class="gh-chip gh-chip--success" data-testid="privacy-acked-badge">
              {t('settings.privacy.acked', {
                n: privacyNotice.notice.version,
                date: formatShortDate(Number(privacyNotice.ackedAt), locale)
              })}
            </span>
          {:else}
            <span class="gh-chip gh-chip--warning">{copyOf(locale, 'privacyNotYetAcked')}</span>
          {/if}
        {/if}
      </div>

      <div class="gh-stack">
        <strong class="gh-meta">{t('privacy.notice.recorded')}</strong>
        <ul class="gh-privacy-list">
          <li>{t('privacy.notice.item.activeTime')}</li>
          <li>{t('privacy.notice.item.prompts', { days: promptRetentionDays })}</li>
          <li>{t('privacy.notice.item.crash')}</li>
        </ul>
        <strong class="gh-meta">{t('privacy.notice.never')}</strong>
        <p class="gh-meta">{t('privacy.notice.never.list')}</p>
      </div>

      {#if privacyNotice?.notice}
        <div class="gh-row">
          <button
            type="button"
            class="gh-btn gh-btn--sm"
            onclick={() => (showFullNotice = !showFullNotice)}
            data-testid="toggle-privacy-notice-btn"
          >
            {showFullNotice ? copyOf(locale, 'privacyNoticeHide') : copyOf(locale, 'privacyNoticeView')}
          </button>
          {#if showFullNotice}
            <button
              type="button"
              class="gh-btn gh-btn--ghost gh-btn--sm"
              onclick={() => (showOtherNoticeLang = !showOtherNoticeLang)}
              data-testid="toggle-privacy-notice-lang"
            >
              {t('privacy.notice.otherLanguage')}
            </button>
          {/if}
        </div>

        {#if showFullNotice && noticeBody}
          <div class="gh-card" data-testid="privacy-notice-full-body">
            <p class="gh-meta">
              {t('privacy.notice.version', {
                n: privacyNotice.notice.version,
                date: formatShortDate(Number(privacyNotice.notice.publishedAt), locale)
              })}
            </p>
            <p>{noticeBody}</p>
          </div>
        {/if}
      {/if}
    </article>

    <!-- `me.crash_reports` toggle (R39: default ON, member can opt out) -->
    <article class="gh-card gh-card--tinted" data-testid="settings-crash-toggle-card">
      <div class="gh-row gh-row--between">
        <label class="gh-row" for="p17-crash-switch">
          <input
            id="p17-crash-switch"
            type="checkbox"
            checked={crashReportsEnabled && crashReportsAdminEnabled}
            disabled={!crashReportsAdminEnabled || busyKey === 'crash'}
            onchange={handleCrashToggle}
            data-testid="crash-reports-toggle"
          />
          <strong>{t('settings.privacy.crashSwitch')}</strong>
        </label>
        <span class="gh-chip {crashReportsEnabled && crashReportsAdminEnabled ? 'gh-chip--success' : ''}">
          {crashReportsEnabled && crashReportsAdminEnabled ? t('common.enable') : t('common.disable')}
        </span>
      </div>

      <p class="gh-meta">{copyOf(locale, 'crashSwitchHelp')}</p>

      {#if !crashReportsAdminEnabled}
        <p class="gh-meta" data-testid="crash-admin-off-note">
          {t('diagnostics.crash.adminOff')}
        </p>
      {:else if !crashReportsEnabled}
        <p class="gh-meta" data-testid="crash-opt-out-note">
          {t('diagnostics.crash.offNote', { days: diagnosticsRetentionDays })}
        </p>
      {/if}
    </article>

    <!-- "My diagnostics" list (WP-186) -->
    <article class="gh-card gh-card--tinted" data-testid="settings-my-diagnostics">
      <div class="gh-row gh-row--between">
        <div class="gh-row">
          <Icon name="diagnostics" size="sm" />
          <strong>{t('diagnostics.mine.title')}</strong>
          <span class="gh-meta">({diagnostics.length})</span>
        </div>

        {#if diagnostics.length > 0}
          {#if confirmDeleteAll}
            <div class="gh-row">
              <button
                type="button"
                class="gh-btn gh-btn--danger gh-btn--sm"
                disabled={busyKey === 'diag:all'}
                onclick={handleDeleteAllDiagnostics}
                data-testid="diagnostics-confirm-delete-all"
              >
                {copyOf(locale, 'diagnosticsDeleteConfirm')}
              </button>
              <button
                type="button"
                class="gh-btn gh-btn--sm"
                onclick={() => (confirmDeleteAll = false)}
              >
                {t('common.cancel')}
              </button>
            </div>
          {:else}
            <button
              type="button"
              class="gh-btn gh-btn--danger gh-btn--sm"
              onclick={() => (confirmDeleteAll = true)}
              data-testid="diagnostics-delete-all-btn"
            >
              {t('diagnostics.mine.deleteAll')}
            </button>
          {/if}
        {/if}
      </div>

      <p class="gh-meta">
        {t('diagnostics.mine.retention', { days: diagnosticsRetentionDays })}
      </p>

      {#if diagnostics.length === 0}
        <div class="gh-empty">{t('diagnostics.mine.empty')}</div>
      {:else}
        <div class="gh-stack">
          {#each diagnostics as report (report.id)}
            <div class="gh-device-row" data-testid="my-diagnostic-row">
              <div class="gh-row gh-row--between">
                <div class="gh-row">
                  <strong class="gh-mono">{report.errorCode || report.id}</strong>
                  <span class="gh-chip">{ClientKind[report.platform]}</span>
                  <span class="gh-meta">v{report.appVersion} ({report.build})</span>
                  <span class="gh-meta">
                    {formatDateTime(report.createdAt, locale, authState.me?.clock24h ?? true)}
                  </span>
                </div>
                <div class="gh-row">
                  {#if report.stack}
                    <button
                      type="button"
                      class="gh-btn gh-btn--sm"
                      onclick={() =>
                        (expandedReportId = expandedReportId === report.id ? '' : report.id)}
                    >
                      {t('common.open')}
                    </button>
                  {/if}
                  <button
                    type="button"
                    class="gh-btn gh-btn--danger gh-btn--sm"
                    disabled={busyKey === `diag:${report.id}`}
                    onclick={() => handleDeleteDiagnostic(report.id)}
                    data-testid="delete-diagnostic-btn"
                  >
                    {t('diagnostics.mine.delete')}
                  </button>
                </div>
              </div>
              {#if expandedReportId === report.id && report.stack}
                <pre class="gh-stack-pre gh-mono">{report.stack}</pre>
              {/if}
            </div>
          {/each}
        </div>
      {/if}
    </article>
  </section>

  <!-- Role-gated read-only Signing link card (R34, R44, R45) -->
  {#if canViewSigningCard}
    <section class="gh-card" aria-labelledby="p17-signing-heading" data-testid="settings-signing-card">
      <div class="gh-row gh-row--between">
        <h2 id="p17-signing-heading" class="gh-section-heading">
          <Icon name="signing" size="sm" />
          <span>{t('settings.signing.cardTitle')}</span>
        </h2>
        <span class="gh-chip">{copyOf(locale, 'signingLinkReadOnly')}</span>
      </div>

      {#if signingSummary?.nextExpiryItem && signingSummary.nextExpiryDate}
        <p class="gh-meta">
          {t('settings.signing.nextExpiry', {
            item: signingSummary.nextExpiryItem,
            date: formatShortDate(signingSummary.nextExpiryDate, locale)
          })}
        </p>
      {/if}

      <p class="gh-meta">
        {t('settings.signing.windowsProvider', {
          label: signingSummary?.windowsProviderLabel || t('signing.windows.unsigned')
        })}
      </p>

      <div>
        <a class="gh-btn gh-btn--sm" href={`${baseHref}/admin/people?tab=signing`}>
          {t('settings.signing.open')}
        </a>
      </div>
    </section>
  {/if}
</section>

<style>
  .gh-device-row {
    padding: var(--gh-space-s3);
    border-radius: var(--gh-radius-card);
    border: 1px solid var(--gh-color-border-default);
    background: var(--gh-color-surface-primary);
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s2);
  }

  .gh-privacy-list {
    margin: 0;
    padding-left: var(--gh-space-s5);
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s1);
    font-size: var(--gh-type-body-compact-size);
    line-height: var(--gh-type-body-compact-line-height);
  }

  .gh-stack-pre {
    margin: 0;
    padding: var(--gh-space-s2);
    border-radius: var(--gh-radius-button);
    background: var(--gh-color-terminal-background);
    color: var(--gh-color-terminal-text);
    overflow-x: auto;
    white-space: pre-wrap;
  }
</style>
