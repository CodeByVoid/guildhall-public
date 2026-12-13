<script lang="ts">
  import { resolve } from '$app/paths';
  import { page } from '$app/state';
  import LibraryPage from '$lib/pages/LibraryPage.svelte';

  const baseHref = resolve('/').replace(/\/$/, '');
  let query = $derived(page.url.searchParams.get('q') ?? '');
</script>

<LibraryPage initialQuery={query} {baseHref} />
