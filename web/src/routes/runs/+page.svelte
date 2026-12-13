<script lang="ts">
  import { resolve } from '$app/paths';
  import RunsHistoryPage from '$lib/pages/RunsHistoryPage.svelte';
  const baseHref = resolve('/').replace(/\/$/, '');
</script>

<RunsHistoryPage {baseHref} />
