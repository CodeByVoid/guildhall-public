<script lang="ts">
  import { resolve } from '$app/paths';
  import { page } from '$app/state';
  import BuildWorkspacePage from '$lib/pages/BuildWorkspacePage.svelte';

  const baseHref = resolve('/').replace(/\/$/, '');
  let jobId = $derived(page.params.id ?? '');
</script>

<BuildWorkspacePage initialJobId={jobId} {baseHref} />
