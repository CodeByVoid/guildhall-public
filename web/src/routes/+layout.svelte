<script lang="ts">
  import { goto } from '$app/navigation';
  import { resolve } from '$app/paths';
  import { page } from '$app/state';
  import type { Component, Snippet } from 'svelte';
  import { AppShell, type NavItem } from '$lib/components';
  import { localeStore, tStore } from '$lib/l10n';
  import {
    parseDeepLink,
    peekPendingDeepLink,
    resolvePostAuthHref,
    savePendingDeepLink
  } from '$lib/net';
  import { authStore, hubStatusStore, streamRefStore } from '$lib/state';

  interface Props {
    children: Snippet;
  }

  let { children }: Props = $props();

  const baseHref = resolve('/').replace(/\/$/, '');

  let auth = $derived($authStore);
  let t = $derived($tStore);
  let pathname = $derived(page.url.pathname);
  let search = $derived(page.url.search);

  let searchModalOpen = $state(false);
  let SearchPaletteModal = $state<
    Component<{ baseHref?: string; onClose: () => void; onNavigate?: (href: string) => void }> | null
  >(null);

  let isWallRoute = $derived(
    pathname === '/wall' ||
      pathname === '/wall/' ||
      pathname.endsWith('/wall') ||
      pathname.endsWith('/wall/')
  );

  let isPublicRoute = $derived(
    isWallRoute ||
      pathname.endsWith('/signin') ||
      pathname.endsWith('/auth/callback') ||
      pathname.endsWith('/auth/reauth')
  );

  let navItems: NavItem[] = $derived([
    { id: 'home', href: resolve('/'), label: t('page.p02.title'), icon: 'home', primary: true },
    { id: 'brief', href: resolve('/brief'), label: t('page.p23.title'), icon: 'brief', primary: true },
    { id: 'projects', href: resolve('/projects'), label: t('page.p03.title'), icon: 'projects', primary: true },
    { id: 'new-thread', href: resolve('/threads/new'), label: t('page.p06.title'), icon: 'thread' },
    { id: 'inbox', href: resolve('/inbox'), label: t('page.p09.title'), icon: 'inbox', primary: true },
    { id: 'runs', href: resolve('/runs'), label: t('page.p12.title'), icon: 'runs' },
    { id: 'builds', href: resolve('/builds'), label: t('page.p08.title'), icon: 'build-queue' },
    { id: 'daily-log', href: resolve('/daily-log'), label: t('page.p25.title'), icon: 'comment' },
    { id: 'analytics', href: resolve('/analytics'), label: t('page.p14.title'), icon: 'diagnostics' },
    { id: 'team', href: resolve('/team'), label: t('page.p15.title'), icon: 'on-duty' },
    { id: 'ledger', href: resolve('/ledger'), label: t('page.p24.title'), icon: 'ledger' },
    { id: 'automations', href: resolve('/automations'), label: t('page.p10.title'), icon: 'automation' },
    { id: 'library', href: resolve('/library'), label: t('page.p13.title'), icon: 'library' },
    { id: 'archive', href: resolve('/archive'), label: t('page.p26.title'), icon: 'archive' },
    { id: 'notifications', href: resolve('/notifications'), label: t('page.p30.title'), icon: 'bell' },
    { id: 'search', href: resolve('/search'), label: t('common.search'), icon: 'search' },
    { id: 'admin-hub', href: resolve('/admin/hub'), label: t('page.p18.title'), icon: 'admin' },
    { id: 'admin-people', href: resolve('/admin/people'), label: t('page.p19.title'), icon: 'roles' },
    { id: 'admin-audit', href: resolve('/admin/audit'), label: t('page.p20.title'), icon: 'diagnostics' },
    { id: 'setup', href: resolve('/setup'), label: t('page.p28.title'), icon: 'hub-status' },
    { id: 'settings', href: resolve('/settings'), label: t('page.p17.title'), icon: 'settings' }
  ]);

  async function openSearchPalette(): Promise<void> {
    if (!SearchPaletteModal) {
      const mod = await import('$lib/pages/SearchPaletteModal.svelte');
      SearchPaletteModal = mod.default;
    }
    searchModalOpen = true;
  }

  function handleGlobalKeydown(ev: KeyboardEvent): void {
    if (isWallRoute || auth.status !== 'authenticated') return;
    if ((ev.metaKey || ev.ctrlKey) && ev.key.toLowerCase() === 'k') {
      ev.preventDefault();
      if (searchModalOpen) {
        searchModalOpen = false;
      } else {
        void openSearchPalette();
      }
    }
  }

  // Keep HubStatusStore admin flag aligned with signed-in member roles.
  $effect(() => {
    hubStatusStore.setIsAdmin(auth.isAdmin);
  });

  // Root layout auth & P21 deep-link guard:
  //   1. Unauthenticated visitors arriving on a deep link have their target saved in sessionStorage
  //      BEFORE redirecting to P01 Sign in, and it stays preserved across the V6 Privacy Notice Gate.
  //   2. Once `auth.status === 'authenticated'`, any pending deep link (or query-form deep link like
  //      `/?thread=thr_1&seq=42` or `/?deeplink=guildhall://...`) navigates straight to the target!
  $effect(() => {
    if (isWallRoute) return;
    const fullPath = `${pathname}${search}`;
    if (auth.status === 'signed_out' && !isPublicRoute) {
      savePendingDeepLink(fullPath, { basePath: baseHref });
      void goto(resolve('/signin'), { replaceState: true });
      return;
    }

    if (auth.status === 'authenticated') {
      // Handle query-form Feishu card links on root (`/?thread=...&seq=...`, `/?alert=...`, `/?deeplink=...`).
      const rootPath = resolve('/');
      const isAtRoot = pathname === rootPath || pathname === `${rootPath}/` || pathname === '/';
      if (isAtRoot && search) {
        const parsed = parseDeepLink(fullPath, baseHref);
        if (parsed.matched && parsed.routePath !== '/') {
          void goto(parsed.href, { replaceState: true });
          return;
        }
      }

      const pending = peekPendingDeepLink();
      if (pathname.endsWith('/signin') || (isAtRoot && pending)) {
        const dest = resolvePostAuthHref({ basePath: baseHref });
        void goto(dest, { replaceState: true });
      }
    }
  });

  // Lazily open the WebSocket stream and attach V6 crash reporter only after authentication succeeds
  // so the initial shell bundle stays well below the 200 KiB gzipped cap (Dev Plan §11.7).
  $effect(() => {
    if (isWallRoute || auth.status !== 'authenticated' || !auth.session) return;

    let disposed = false;
    let cleanupVisibility: (() => void) | null = null;
    let disconnectStream: (() => void) | null = null;
    let detachCrashReporter: (() => void) | null = null;

    void import('$lib/net/stream').then(({ StreamClient }) => {
      if (disposed || !auth.session) return;
      const client = new StreamClient({
        url: auth.hubOrigin || undefined,
        deviceId: auth.session.deviceId,
        appVersion: '0.1.0',
        getLanguage: () => localeStore.current(),
        getAccessToken: () => authStore.authClient.accessToken,
        onTokenExpired: async () => {
          const rotated = await authStore.authClient.refresh();
          return rotated?.accessToken ?? null;
        },
        onDeviceRevoked: () => {
          void authStore.signOut();
        },
        onPrivacyAckRequired: () => {
          void authStore.triggerPrivacyGate();
        },
        onHubStatus: (hs) => {
          hubStatusStore.applyHubStatusProto(hs);
        },
        onStateChange: (st) => {
          hubStatusStore.setConnectionState({
            connected: st.status === 'connected',
            disconnectedSince: st.disconnectedSince,
            nextRetryAt: st.nextRetryAt,
            serverTimeOffsetMs: st.serverTimeOffsetMs
          });
        }
      });
      streamRefStore.set({
        subscribe: (topic, fn, fromSeq) => client.subscribe(topic, fn, fromSeq),
        sendTyping: (tid) => client.sendTyping(tid)
      });
      disconnectStream = () => {
        streamRefStore.set(null);
        client.disconnect();
      };
      cleanupVisibility = client.attachVisibilityLifecycle();
      client.connect();
    });

    void import('$lib/net/crashReporter').then(({ H5CrashReporter }) => {
      if (disposed) return;
      const reporter = new H5CrashReporter({
        guildClient: authStore.guildClient,
        appVersion: '0.1.0',
        buildNumber: '1',
        getPolicy: () => {
          const cur = authStore.current();
          return {
            memberEnabled: cur.me?.crashReports ?? true,
            adminEnabled: cur.me?.crashReportsAdminEnabled ?? true
          };
        }
      });
      const detach = reporter.attachWindowListeners();
      detachCrashReporter = () => {
        detach();
        reporter.dispose();
      };
    });

    return () => {
      disposed = true;
      cleanupVisibility?.();
      disconnectStream?.();
      detachCrashReporter?.();
    };
  });
</script>

<svelte:window onkeydown={handleGlobalKeydown} />

{#if isWallRoute}
  {@render children()}
{:else}
  <AppShell
    currentPath={pathname}
    {navItems}
    adminHref={resolve('/admin/hub')}
    onOpenSearch={() => void openSearchPalette()}
  >
    {@render children()}
  </AppShell>
{/if}

{#if !isWallRoute && searchModalOpen && SearchPaletteModal}
  <SearchPaletteModal
    {baseHref}
    onClose={() => (searchModalOpen = false)}
    onNavigate={(href) => void goto(href)}
  />
{/if}
