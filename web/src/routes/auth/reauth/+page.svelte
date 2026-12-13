<script lang="ts">
  // H5 Feishu emergency re-authentication route (`/auth/reauth`, Dev Plan §11.12, R36, WP-195).
  // - Without `?code=...`: saves optional `?return=...` target and initiates `REDIRECT_KIND_REAUTH`
  //   (Feishu H5 JSSDK inside Feishu, or browser PKCE OAuth redirect outside Feishu).
  // - With `?code=...`: exchanges the fresh one-time code to refresh session `reauth_at` and returns
  //   directly to the P18 Admin Hub route.

  import { goto } from '$app/navigation';
  import { resolve } from '$app/paths';
  import { onMount } from 'svelte';
  import { tStore } from '$lib/l10n';
  import {
    consumePendingReauthReturn,
    resolvePostAuthHref,
    savePendingReauthReturn,
    toAppHref
  } from '$lib/net';
  import { authStore } from '$lib/state';

  let t = $derived($tStore);
  let auth = $derived($authStore);
  let statusText = $state('');
  const baseHref = resolve('/').replace(/\/$/, '');

  onMount(async () => {
    const url = new URL(window.location.href);
    const returnParam = url.searchParams.get('return');
    if (returnParam) {
      savePendingReauthReturn(returnParam, { basePath: baseHref });
    }

    const code = url.searchParams.get('code');
    const error = url.searchParams.get('error');

    if (code || error) {
      await authStore.handleOAuthCallback(window.location.href);
      const cur = authStore.current();
      if (cur.status === 'authenticated') {
        const reauthDest = consumePendingReauthReturn();
        const dest = reauthDest
          ? toAppHref(reauthDest, baseHref)
          : resolvePostAuthHref({ basePath: baseHref, fallbackRoute: '/admin/hub' });
        await goto(dest, { replaceState: true });
      } else if (cur.status === 'signed_out') {
        await goto(resolve('/signin'), { replaceState: true });
      }
      return;
    }

    // No callback code yet: start fresh Feishu re-authentication flow.
    statusText = t('signin.connecting');
    try {
      const env = authStore.authClient.feishuEnv;
      if (env.isFeishuWebview && (env.hasRequestAccess || env.hasRequestAuthCode)) {
        await authStore.authClient.signInWithFeishuJSSDK({ reauth: true });
        const reauthDest = consumePendingReauthReturn();
        await goto(toAppHref(reauthDest ?? '/admin/hub', baseHref), { replaceState: true });
      } else {
        await authStore.authClient.startBrowserOAuth({ reauth: true });
      }
    } catch (err) {
      statusText = err instanceof Error ? err.message : t('admin.emergency.cancelled');
    }
  });
</script>

<section class="gh-callback" role="status" data-testid="page-auth-reauth">
  <p>{statusText || (auth.authError ? auth.authError.message : t('signin.connecting'))}</p>
</section>

<style>
  .gh-callback {
    display: flex;
    align-items: center;
    justify-content: center;
    min-height: 50vh;
    color: var(--gh-color-text-secondary);
    font-size: var(--gh-type-body-size);
  }
</style>
