<script lang="ts">
  import { resolve } from '$app/paths';
  import { page } from '$app/state';
  import DailyLogPage from '$lib/pages/DailyLogPage.svelte';

  const baseHref = resolve('/').replace(/\/$/, '');
  let date = $derived(page.url.searchParams.get('date') ?? '');
</script>

<DailyLogPage initialDate={date} {baseHref} />
