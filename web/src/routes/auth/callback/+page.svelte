<script lang="ts">
  import { goto } from '$app/navigation';
  import { resolve } from '$app/paths';
  import { onMount } from 'svelte';
  import { tStore } from '$lib/l10n';
  import { resolvePostAuthHref } from '$lib/net';
  import { authStore } from '$lib/state';

  let t = $derived($tStore);
  let auth = $derived($authStore);
  const baseHref = resolve('/').replace(/\/$/, '');

  onMount(async () => {
    await authStore.handleOAuthCallback(window.location.href);
    const cur = authStore.current();
    if (cur.status === 'authenticated') {
      const dest = resolvePostAuthHref({ basePath: baseHref });
      await goto(dest, { replaceState: true });
    } else if (cur.status === 'signed_out') {
      await goto(resolve('/signin'), { replaceState: true });
    }
    // If cur.status === 'privacy_gate', remain parked until user acknowledges the V6 privacy notice;
    // the pending deep link stays preserved in sessionStorage and activates right after ack.
  });
</script>

<section class="gh-callback" role="status">
  <p>{auth.authError ? auth.authError.message : t('signin.connecting')}</p>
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
