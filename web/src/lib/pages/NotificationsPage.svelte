<script lang="ts">
  // P30 Notifications (Dev Plan §11.1, §14.1, P15 focus hold).
  // - Focus-hold timer (`focus_until`) with presets & clear
  // - Notification channel preferences (Feishu / Push / In-app)
  // - Notification history with Read / Unread / Held state, Mark read & Mark all read

  import { create } from '@bufbuild/protobuf';
  import { onMount } from 'svelte';
  import { UpdateProfileRequestSchema } from '$lib/gen/guildhall/v1/me_pb';
  import {
    MarkAllReadRequestSchema,
    MarkReadRequestSchema,
    NotificationPreferenceSchema,
    NotificationService,
    NotificationServiceListRequestSchema,
    NotificationState,
    UpdatePreferencesRequestSchema,
    type Notification,
    type NotificationPreference
  } from '$lib/gen/guildhall/v1/notification_pb';
  import { formatClockTime, localeStore, tStore } from '$lib/l10n';
  import { createIdempotencyKey, parseGuildError } from '$lib/net';
  import { authStore, type AuthStore } from '$lib/state';
  import Icon from '$lib/components/Icon.svelte';
  import { copyOf, type H5CopyKey } from './copy';
  import { formatDateTime } from './format';
  import './styles.css';

  export interface NotificationsPageData {
    readonly notifications: readonly Notification[];
    readonly preferences: readonly NotificationPreference[];
    readonly focusUntil?: number | null;
  }

  export interface NotificationsPageApi {
    list?: () => Promise<{
      notifications: readonly Notification[];
      preferences: readonly NotificationPreference[];
    }>;
    markRead?: (ids: string[]) => Promise<void>;
    markAllRead?: () => Promise<void>;
    updatePreferences?: (prefs: readonly NotificationPreference[]) => Promise<void>;
    updateFocusUntil?: (focusUntilMs: number) => Promise<void>;
  }

  interface Props {
    auth?: AuthStore;
    initialData?: NotificationsPageData;
    api?: NotificationsPageApi;
    baseHref?: string;
  }

  let { auth = authStore, initialData, api, baseHref = '' }: Props = $props();

  let authState = $derived($auth);
  let locale = $derived($localeStore);
  let t = $derived($tStore);

  const DEFAULT_PREFS = [
    create(NotificationPreferenceSchema, { kind: 'tag', feishu: true, push: true, inApp: true }),
    create(NotificationPreferenceSchema, { kind: 'needs_input', feishu: true, push: true, inApp: true }),
    create(NotificationPreferenceSchema, { kind: 'job_ended', feishu: false, push: true, inApp: true }),
    create(NotificationPreferenceSchema, { kind: 'signoff', feishu: true, push: true, inApp: true }),
    create(NotificationPreferenceSchema, { kind: 'alert_routed', feishu: true, push: true, inApp: true })
  ];

  let notifications = $state<readonly Notification[]>([]);
  let preferences = $state<NotificationPreference[]>(DEFAULT_PREFS.map((p) => ({ ...p })));
  let focusUntil = $state<number>(0);
  let filter = $state<'all' | 'unread' | 'held'>('all');
  let loading = $state(false);
  let savingPrefs = $state(false);
  let prefsSaved = $state(false);
  let errorText = $state('');

  $effect(() => {
    if (!initialData) return;
    notifications = initialData.notifications;
    preferences =
      initialData.preferences.length > 0
        ? initialData.preferences.map((p) => ({ ...p }))
        : DEFAULT_PREFS.map((p) => ({ ...p }));
    focusUntil = initialData.focusUntil ?? 0;
  });

  async function loadNotifications(): Promise<void> {
    if (initialData && !api?.list) return;
    loading = true;
    errorText = '';
    try {
      if (api?.list) {
        const res = await api.list();
        notifications = res.notifications;
        if (res.preferences.length > 0) {
          preferences = res.preferences.map((p) => ({ ...p }));
        }
      } else {
        const svc = auth.guildClient.service(NotificationService);
        const resp = await svc.list(create(NotificationServiceListRequestSchema, {}));
        notifications = resp.notifications;
        if (resp.preferences.length > 0) {
          preferences = resp.preferences.map((p) => ({ ...p }));
        }
        if (authState.me?.member?.focusUntil) {
          focusUntil = Number(authState.me.member.focusUntil);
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
      void loadNotifications();
    }
  });

  async function setFocusMinutes(minutes: number): Promise<void> {
    const targetMs = minutes > 0 ? Date.now() + minutes * 60_000 : 0;
    errorText = '';
    try {
      if (api?.updateFocusUntil) {
        await api.updateFocusUntil(targetMs);
      } else {
        await auth.guildClient.me.updateProfile(
          create(UpdateProfileRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            focusUntil: BigInt(targetMs)
          })
        );
      }
      focusUntil = targetMs;
    } catch (err) {
      errorText = parseGuildError(err).message;
    }
  }

  async function savePreferences(): Promise<void> {
    savingPrefs = true;
    prefsSaved = false;
    errorText = '';
    try {
      if (api?.updatePreferences) {
        await api.updatePreferences(preferences);
      } else {
        const svc = auth.guildClient.service(NotificationService);
        await svc.updatePreferences(
          create(UpdatePreferencesRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            preferences
          })
        );
      }
      prefsSaved = true;
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      savingPrefs = false;
    }
  }

  async function handleMarkRead(id: string): Promise<void> {
    try {
      if (api?.markRead) {
        await api.markRead([id]);
      } else {
        const svc = auth.guildClient.service(NotificationService);
        await svc.markRead(
          create(MarkReadRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            ids: [id]
          })
        );
      }
      notifications = notifications.map((n) =>
        n.id === id ? { ...n, state: NotificationState.READ } : n
      );
    } catch (err) {
      errorText = parseGuildError(err).message;
    }
  }

  async function handleMarkAllRead(): Promise<void> {
    try {
      if (api?.markAllRead) {
        await api.markAllRead();
      } else {
        const svc = auth.guildClient.service(NotificationService);
        await svc.markAllRead(
          create(MarkAllReadRequestSchema, { idempotencyKey: createIdempotencyKey() })
        );
      }
      notifications = notifications.map((n) => ({ ...n, state: NotificationState.READ }));
    } catch (err) {
      errorText = parseGuildError(err).message;
    }
  }

  function kindCopyKey(kind: string): H5CopyKey {
    if (kind === 'tag') return 'kindTag';
    if (kind === 'needs_input') return 'kindNeedsInput';
    if (kind === 'job_ended') return 'kindJobEnded';
    if (kind === 'signoff') return 'kindSignoff';
    return 'kindAlertRouted';
  }

  let focusActive = $derived(focusUntil > Date.now());
  let filteredNotifications = $derived.by(() => {
    if (filter === 'unread') {
      return notifications.filter((n) => n.state === NotificationState.UNREAD);
    }
    if (filter === 'held') {
      return notifications.filter((n) => n.state === NotificationState.HELD);
    }
    return notifications;
  });
</script>

<section class="gh-page" aria-labelledby="p30-title" data-testid="page-p30-notifications">
  <header class="gh-page-header">
    <div class="gh-page-title-group">
      <Icon name="bell" size="lg" />
      <h1 id="p30-title" class="gh-page-title">{t('notifications.title')}</h1>
    </div>

    <button
      type="button"
      class="gh-btn gh-btn--sm"
      onclick={handleMarkAllRead}
      data-testid="notif-mark-all-read"
    >
      {t('notifications.markAllRead')}
    </button>
  </header>

  {#if errorText}
    <div class="gh-card gh-card--critical" role="alert">{errorText}</div>
  {/if}

  <!-- Focus-hold timer (`focus_until`) -->
  <section class="gh-card" aria-labelledby="p30-focus-heading" data-testid="notif-focus-hold">
    <div class="gh-row gh-row--between">
      <div>
        <h2 id="p30-focus-heading" class="gh-section-heading">{copyOf(locale, 'focusHoldTitle')}</h2>
        <p class="gh-meta">{copyOf(locale, 'focusHoldBody')}</p>
      </div>
      {#if focusActive}
        <span class="gh-chip gh-chip--warning" data-testid="focus-active-badge">
          {copyOf(locale, 'focusHoldActiveUntil')}
          {formatClockTime(focusUntil, locale, authState.me?.clock24h ?? true)}
        </span>
      {:else}
        <span class="gh-chip">{copyOf(locale, 'focusHoldOff')}</span>
      {/if}
    </div>

    <div class="gh-row">
      <button type="button" class="gh-btn gh-btn--sm" onclick={() => setFocusMinutes(30)} data-testid="focus-30m-btn">
        {copyOf(locale, 'focusHold30m')}
      </button>
      <button type="button" class="gh-btn gh-btn--sm" onclick={() => setFocusMinutes(60)} data-testid="focus-1h-btn">
        {copyOf(locale, 'focusHold1h')}
      </button>
      <button type="button" class="gh-btn gh-btn--sm" onclick={() => setFocusMinutes(120)}>
        {copyOf(locale, 'focusHold2h')}
      </button>
      <button type="button" class="gh-btn gh-btn--sm" onclick={() => setFocusMinutes(240)}>
        {copyOf(locale, 'focusHold4h')}
      </button>
      {#if focusActive}
        <button type="button" class="gh-btn gh-btn--danger gh-btn--sm" onclick={() => setFocusMinutes(0)} data-testid="focus-clear-btn">
          {copyOf(locale, 'focusHoldClear')}
        </button>
      {/if}
    </div>
  </section>

  <!-- Notification delivery preferences (Feishu / Push / In-app) -->
  <section class="gh-card" aria-labelledby="p30-prefs-heading" data-testid="notif-preferences">
    <div class="gh-row gh-row--between">
      <h2 id="p30-prefs-heading" class="gh-section-heading">{copyOf(locale, 'prefsTitle')}</h2>
      <div class="gh-row">
        {#if prefsSaved}
          <span class="gh-chip gh-chip--success">{copyOf(locale, 'prefsSaved')}</span>
        {/if}
        <button
          type="button"
          class="gh-btn gh-btn--primary gh-btn--sm"
          disabled={savingPrefs}
          onclick={savePreferences}
          data-testid="notif-save-prefs-btn"
        >
          {t('common.save')}
        </button>
      </div>
    </div>

    <div class="gh-prefs-table">
      <div class="gh-prefs-row gh-prefs-row--head">
        <span>{copyOf(locale, 'prefsKind')}</span>
        <span>{copyOf(locale, 'prefsFeishu')}</span>
        <span>{copyOf(locale, 'prefsPush')}</span>
        <span>{copyOf(locale, 'prefsInApp')}</span>
      </div>

      {#each preferences as pref, idx (pref.kind)}
        <div class="gh-prefs-row" data-testid={`pref-row-${pref.kind}`}>
          <span>{copyOf(locale, kindCopyKey(pref.kind))}</span>
          <input
            type="checkbox"
            checked={pref.feishu}
            aria-label={`${pref.kind} ${copyOf(locale, 'prefsFeishu')}`}
            onchange={(e) => {
              preferences[idx] = { ...pref, feishu: (e.currentTarget as HTMLInputElement).checked };
            }}
          />
          <input
            type="checkbox"
            checked={pref.push}
            aria-label={`${pref.kind} ${copyOf(locale, 'prefsPush')}`}
            onchange={(e) => {
              preferences[idx] = { ...pref, push: (e.currentTarget as HTMLInputElement).checked };
            }}
          />
          <input
            type="checkbox"
            checked={pref.inApp}
            aria-label={`${pref.kind} ${copyOf(locale, 'prefsInApp')}`}
            onchange={(e) => {
              preferences[idx] = { ...pref, inApp: (e.currentTarget as HTMLInputElement).checked };
            }}
          />
        </div>
      {/each}
    </div>
  </section>

  <!-- Notification history -->
  <section class="gh-card" aria-labelledby="p30-history-heading" data-testid="notif-history">
    <div class="gh-row gh-row--between">
      <h2 id="p30-history-heading" class="gh-section-heading">{copyOf(locale, 'historyTitle')}</h2>
      <div class="gh-row">
        <button
          type="button"
          class="gh-tab"
          class:gh-tab--active={filter === 'all'}
          onclick={() => (filter = 'all')}
        >
          {copyOf(locale, 'all')}
        </button>
        <button
          type="button"
          class="gh-tab"
          class:gh-tab--active={filter === 'unread'}
          onclick={() => (filter = 'unread')}
        >
          {copyOf(locale, 'unread')}
        </button>
        <button
          type="button"
          class="gh-tab"
          class:gh-tab--active={filter === 'held'}
          onclick={() => (filter = 'held')}
        >
          {copyOf(locale, 'held')}
        </button>
      </div>
    </div>

    {#if loading && notifications.length === 0}
      <p class="gh-meta">{t('common.loading')}</p>
    {:else if filteredNotifications.length === 0}
      <div class="gh-empty">{t('notifications.empty')}</div>
    {:else}
      <div class="gh-stack">
        {#each filteredNotifications as n (n.id)}
          <div class="gh-row gh-row--between gh-notif-row" data-testid="notif-history-row">
            <div class="gh-stack">
              <div class="gh-row">
                <strong>{n.params.summary || n.titleKey || n.kind}</strong>
                <span
                  class="gh-chip {n.state === NotificationState.UNREAD
                    ? 'gh-chip--brand'
                    : n.state === NotificationState.HELD
                      ? 'gh-chip--warning'
                      : ''}"
                >
                  {n.state === NotificationState.UNREAD
                    ? copyOf(locale, 'unread')
                    : n.state === NotificationState.HELD
                      ? copyOf(locale, 'held')
                      : copyOf(locale, 'read')}
                </span>
              </div>
              <span class="gh-meta">
                {formatDateTime(n.at, locale, authState.me?.clock24h ?? true)}
                {#if n.link}
                  · <a class="gh-link" href={n.link.startsWith('/') ? `${baseHref}${n.link}` : n.link}>{t('common.open')}</a>
                {/if}
              </span>
            </div>

            {#if n.state === NotificationState.UNREAD}
              <button type="button" class="gh-btn gh-btn--sm" onclick={() => handleMarkRead(n.id)}>
                {t('inbox.markRead')}
              </button>
            {/if}
          </div>
        {/each}
      </div>
    {/if}
  </section>
</section>

<style>
  .gh-prefs-table {
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s1);
  }

  .gh-prefs-row {
    display: grid;
    grid-template-columns: 2fr repeat(3, minmax(48px, 1fr));
    align-items: center;
    gap: var(--gh-space-s2);
    padding: var(--gh-space-s2);
    border-radius: var(--gh-radius-button);
    background: var(--gh-color-surface-secondary);
  }

  .gh-prefs-row--head {
    background: transparent;
    font-size: var(--gh-type-caption-size);
    font-weight: var(--gh-font-weight-semibold);
    color: var(--gh-color-text-secondary);
  }

  .gh-notif-row {
    padding: var(--gh-space-s3);
    border-radius: var(--gh-radius-card);
    border: 1px solid var(--gh-color-border-default);
    background: var(--gh-color-surface-secondary);
  }
</style>
