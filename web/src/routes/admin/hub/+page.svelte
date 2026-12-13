<script lang="ts">
  import { resolve } from '$app/paths';
  import { page } from '$app/state';
  import type { AdminHubTab } from '$lib/net';
  import AdminHubPage from '$lib/pages/AdminHubPage.svelte';

  const baseHref = resolve('/').replace(/\/$/, '');
  const validTabs = new Set<AdminHubTab>(['health', 'queue', 'storage', 'walls', 'diagnostics']);

  let tab = $derived.by((): AdminHubTab => {
    const raw = page.url.searchParams.get('tab');
    return raw && validTabs.has(raw as AdminHubTab) ? (raw as AdminHubTab) : 'health';
  });
  let alertId = $derived(page.url.searchParams.get('alert') || null);
</script>

<AdminHubPage initialTab={tab} highlightedAlertId={alertId} {baseHref} />
