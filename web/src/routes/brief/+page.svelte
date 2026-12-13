<script lang="ts">
  import { resolve } from '$app/paths';
  import { page } from '$app/state';
  import MorningBriefPage from '$lib/pages/MorningBriefPage.svelte';

  const baseHref = resolve('/').replace(/\/$/, '');
  let date = $derived(page.url.searchParams.get('date') ?? '');
</script>

<MorningBriefPage initialDate={date} {baseHref} />
