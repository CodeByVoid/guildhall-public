<script lang="ts">
  import { resolve } from '$app/paths';
  import { page } from '$app/state';
  import RunDetailPage from '$lib/pages/RunDetailPage.svelte';

  const baseHref = resolve('/').replace(/\/$/, '');
  let runId = $derived(page.params.id ?? '');
</script>

<RunDetailPage {runId} {baseHref} />
