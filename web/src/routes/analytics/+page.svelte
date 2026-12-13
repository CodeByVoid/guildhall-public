<script lang="ts">
  import { resolve } from '$app/paths';
  import { page } from '$app/state';
  import AnalyticsPage from '$lib/pages/AnalyticsPage.svelte';

  const baseHref = resolve('/').replace(/\/$/, '');
  let date = $derived(page.url.searchParams.get('date') ?? '');
</script>

<AnalyticsPage initialDate={date} {baseHref} />
