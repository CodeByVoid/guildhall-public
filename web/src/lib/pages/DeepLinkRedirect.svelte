<script lang="ts">
  // Lightweight P21 deep-link redirector for alias routes (e.g. `/thread/[id]`, `/alert/[id]`, `/job/[id]`).
  import { goto } from '$app/navigation';
  import { resolve } from '$app/paths';
  import { page } from '$app/state';
  import { onMount } from 'svelte';
  import { parseDeepLink } from '$lib/net';
  import { tStore } from '$lib/l10n';

  let t = $derived($tStore);
  const baseHref = resolve('/').replace(/\/$/, '');

  onMount(() => {
    const parsed = parseDeepLink(`${page.url.pathname}${page.url.search}`, baseHref);
    void goto(parsed.href, { replaceState: true });
  });
</script>

<section class="gh-empty" role="status" data-testid="p21-deeplink-redirect">
  {t('common.loading')}
</section>
