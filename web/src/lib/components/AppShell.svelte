<script lang="ts">
  // Static responsive Guild Hall application shell (mobile H5 + desktop browser)
  // (Dev Plan §7.13, §11.1, §14.2, R22, R38, R46, R48).

  import type { Snippet } from 'svelte';
  import { localeStore, tStore, type Locale } from '$lib/l10n';
  import { authStore, hubStatusStore, type AuthStore, type HubStatusStore } from '$lib/state';
  import { iconsSpriteSvg, themeStore, type ThemePreference } from '$lib/tokens';
  import HubStatusIndicator from './HubStatusIndicator.svelte';
  import Icon from './Icon.svelte';
  import type { NavItem } from './nav';
  import PrivacyNoticeGate from './PrivacyNoticeGate.svelte';

  interface Props {
    auth?: AuthStore;
    hubStatus?: HubStatusStore;
    currentPath?: string;
    navItems?: readonly NavItem[];
    adminHref?: string;
    onOpenSearch?: () => void;
    children: Snippet;
  }

  let {
    auth = authStore,
    hubStatus = hubStatusStore,
    currentPath = '/',
    navItems = [],
    adminHref = '/admin/hub',
    onOpenSearch,
    children
  }: Props = $props();

  function isNavActive(href: string, path: string): boolean {
    if (href === '/' || href.endsWith('/app') || href.endsWith('/app/')) {
      return path === href || path === `${href}/`;
    }
    return path === href || path.startsWith(`${href}/`);
  }

  let authState = $derived($auth);
  let statusSnap = $derived($hubStatus);
  let locale = $derived($localeStore);
  let theme = $derived($themeStore);
  let t = $derived($tStore);

  let isAuthenticated = $derived(authState.status === 'authenticated');

  let profileChipText = $derived.by(() => {
    const profile = statusSnap.status?.profile;
    if (!profile) return '';
    if (profile.name === 'PROFILE_NAME_LEAN') return t('hub.profile.chip.lean');
    if (profile.name === 'PROFILE_NAME_STANDARD') return t('hub.profile.chip.standard');
    if (profile.name === 'PROFILE_NAME_PLUS') return t('hub.profile.chip.plus');
    return profile.display_name || '';
  });

  function themeLabel(pref: ThemePreference): string {
    if (pref === 'light') return t('settings.theme.light');
    if (pref === 'dark') return t('settings.theme.dark');
    return t('settings.theme.system');
  }

  function handleLocaleChange(event: Event): void {
    const val = (event.currentTarget as HTMLSelectElement).value as Locale;
    localeStore.set(val);
  }

  function handleThemeChange(event: Event): void {
    const val = (event.currentTarget as HTMLSelectElement).value as ThemePreference;
    themeStore.set(val);
  }
</script>

<div class="gh-sprite-host" aria-hidden="true">
  <!-- eslint-disable-next-line svelte/no-at-html-tags -->
  {@html iconsSpriteSvg}
</div>

<div class="gh-shell">
  <header class="gh-shell__header">
    <div class="gh-shell__brand">
      <span class="gh-shell__logo">
        <Icon name="guild-mark" size="md" />
      </span>
      <span class="gh-shell__app-name">{t('common.appName')}</span>
      {#if profileChipText}
        <span class="gh-shell__profile-chip" data-testid="hub-profile-chip">{profileChipText}</span>
      {/if}
    </div>

    <div class="gh-shell__controls">
      <HubStatusIndicator store={hubStatus} {adminHref} />

      {#if isAuthenticated && onOpenSearch}
        <button
          type="button"
          class="gh-shell__search-btn"
          aria-label={t('page.p16.title')}
          data-testid="shell-search-trigger"
          onclick={onOpenSearch}
        >
          <Icon name="search" size="sm" />
          <span class="gh-shell__search-label">{t('common.search')}</span>
        </button>
      {/if}

      <label class="gh-shell__control" aria-label={t('settings.language.title')}>
        <select
          class="gh-shell__select"
          value={locale}
          aria-label={t('settings.language.title')}
          onchange={handleLocaleChange}
        >
          <option value="en">{t('settings.language.en')}</option>
          <option value="zh-Hans">{t('settings.language.zhHans')}</option>
        </select>
      </label>

      <label class="gh-shell__control" aria-label={t('settings.theme.title')}>
        <select
          class="gh-shell__select"
          value={theme}
          aria-label={t('settings.theme.title')}
          onchange={handleThemeChange}
        >
          <option value="system">{themeLabel('system')}</option>
          <option value="light">{themeLabel('light')}</option>
          <option value="dark">{themeLabel('dark')}</option>
        </select>
      </label>

      {#if isAuthenticated && authState.session}
        <button
          type="button"
          class="gh-shell__signout"
          onclick={() => auth.signOut()}
        >
          {authState.me?.member?.name || authState.session.memberId}
        </button>
      {/if}
    </div>
  </header>

  <div class="gh-shell__body" class:gh-shell__body--with-nav={isAuthenticated && navItems.length > 0}>
    {#if isAuthenticated && navItems.length > 0}
      <nav class="gh-shell__nav" aria-label="Primary">
        {#each navItems as item (item.id)}
          {@const active = isNavActive(item.href, currentPath)}
          <a
            class="gh-shell__nav-link"
            class:gh-shell__nav-link--active={active}
            href={item.href}
            aria-current={active ? 'page' : undefined}
          >
            <Icon name={item.icon} size="sm" />
            <span class="gh-shell__nav-label">{item.label}</span>
            {#if item.badge && item.badge > 0}
              <span class="gh-shell__nav-badge">{item.badge}</span>
            {/if}
          </a>
        {/each}
      </nav>
    {/if}

    <main class="gh-shell__main">
      {@render children()}
    </main>
  </div>
</div>

{#if authState.status === 'privacy_gate'}
  <PrivacyNoticeGate
    noticeResponse={authState.privacyNotice}
    loading={authState.privacyLoading}
    submitting={authState.privacySubmitting}
    error={authState.privacyError}
    onAck={() => auth.ackPrivacyNotice()}
    onRetry={() => auth.loadPrivacyNotice()}
  />
{/if}

<style>
  :global(*, *::before, *::after) {
    box-sizing: border-box;
  }

  :global(html, body) {
    margin: 0;
    padding: 0;
    min-height: 100%;
    background: var(--gh-color-surface-canvas);
    color: var(--gh-color-text-primary);
    font-family: var(--gh-font-sans);
    font-size: var(--gh-type-body-size);
    line-height: var(--gh-type-body-line-height);
    -webkit-font-smoothing: antialiased;
  }

  .gh-sprite-host {
    position: absolute;
    width: 0;
    height: 0;
    overflow: hidden;
    pointer-events: none;
  }

  .gh-shell {
    min-height: 100dvh;
    display: flex;
    flex-direction: column;
  }

  .gh-shell__header {
    position: sticky;
    top: 0;
    z-index: 30;
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: var(--gh-space-s3);
    padding: var(--gh-space-s3) var(--gh-space-s4);
    background: var(--gh-color-surface-primary);
    border-bottom: 1px solid var(--gh-color-border-default);
  }

  .gh-shell__brand {
    display: inline-flex;
    align-items: center;
    gap: var(--gh-space-s2);
  }

  .gh-shell__logo {
    display: inline-flex;
    align-items: center;
    color: var(--gh-color-brand-primary);
  }

  .gh-shell__app-name {
    font-size: var(--gh-type-headline-size);
    line-height: var(--gh-type-headline-line-height);
    font-weight: var(--gh-font-weight-semibold);
    color: var(--gh-color-text-primary);
  }

  /* Neutral hub profile chip (R46, ADR 0060: never warning or critical colour). */
  .gh-shell__profile-chip {
    display: inline-flex;
    align-items: center;
    padding: var(--gh-space-s1) var(--gh-space-s2);
    border-radius: var(--gh-radius-tag);
    border: 1px solid var(--gh-color-chip-neutral-border);
    background: var(--gh-color-chip-neutral-bg);
    color: var(--gh-color-chip-neutral-text);
    font-size: var(--gh-type-caption-size);
    line-height: var(--gh-type-caption-line-height);
    font-weight: var(--gh-font-weight-medium);
  }

  .gh-shell__controls {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--gh-space-s2);
  }

  .gh-shell__select,
  .gh-shell__signout,
  .gh-shell__search-btn {
    display: inline-flex;
    align-items: center;
    gap: var(--gh-space-s1);
    padding: var(--gh-space-s1) var(--gh-space-s2);
    border-radius: var(--gh-radius-button);
    border: 1px solid var(--gh-color-border-default);
    background: var(--gh-color-surface-secondary);
    color: var(--gh-color-text-primary);
    font-family: var(--gh-font-sans);
    font-size: var(--gh-type-label-size);
    line-height: var(--gh-type-label-line-height);
    cursor: pointer;
  }

  .gh-shell__search-label {
    display: none;
  }

  @media (min-width: 640px) {
    .gh-shell__search-label {
      display: inline;
    }
  }

  .gh-shell__body {
    flex: 1;
    display: flex;
    flex-direction: column;
  }

  .gh-shell__nav {
    position: sticky;
    bottom: 0;
    z-index: 25;
    display: flex;
    align-items: center;
    justify-content: flex-start;
    gap: var(--gh-space-s1);
    padding: var(--gh-space-s2);
    overflow-x: auto;
    background: var(--gh-color-surface-primary);
    border-top: 1px solid var(--gh-color-border-default);
    order: 2;
  }

  .gh-shell__nav-link {
    display: inline-flex;
    align-items: center;
    gap: var(--gh-space-s2);
    padding: var(--gh-space-s2) var(--gh-space-s3);
    border-radius: var(--gh-radius-button);
    color: var(--gh-color-text-secondary);
    text-decoration: none;
    font-size: var(--gh-type-label-size);
    font-weight: var(--gh-font-weight-medium);
    white-space: nowrap;
    flex-shrink: 0;
  }

  .gh-shell__nav-badge {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    padding: 0 var(--gh-space-s1);
    border-radius: var(--gh-radius-pill);
    background: var(--gh-color-brand-primary);
    color: var(--gh-color-brand-on-primary);
    font-size: var(--gh-type-micro-size);
    line-height: var(--gh-type-micro-line-height);
    font-weight: var(--gh-font-weight-semibold);
  }

  .gh-shell__nav-link--active {
    background: var(--gh-color-brand-primary-tint);
    color: var(--gh-color-brand-primary);
  }

  .gh-shell__main {
    flex: 1;
    padding: var(--gh-space-s4);
    order: 1;
    min-width: 0;
  }

  @media (min-width: 768px) {
    .gh-shell__body--with-nav {
      flex-direction: row;
    }

    .gh-shell__nav {
      position: static;
      flex-direction: column;
      align-items: stretch;
      justify-content: flex-start;
      width: 224px;
      flex-shrink: 0;
      overflow-x: visible;
      padding: var(--gh-space-s4) var(--gh-space-s3);
      border-top: none;
      border-right: 1px solid var(--gh-color-border-default);
      order: 1;
    }

    .gh-shell__main {
      padding: var(--gh-space-s6);
      order: 2;
    }
  }
</style>
