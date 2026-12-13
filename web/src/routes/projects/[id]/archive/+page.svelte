<script lang="ts">
  import { resolve } from '$app/paths';
  import { page } from '$app/state';
  import StageArchivePage from '$lib/pages/StageArchivePage.svelte';

  const baseHref = resolve('/').replace(/\/$/, '');
</script>

<StageArchivePage projectId={page.params.id ?? ''} {baseHref} />
