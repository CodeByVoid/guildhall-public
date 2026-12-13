<script lang="ts">
  import { resolve } from '$app/paths';
  import { page } from '$app/state';
  import ProjectOverviewPage from '$lib/pages/ProjectOverviewPage.svelte';
  const baseHref = resolve('/').replace(/\/$/, '');
</script>

<ProjectOverviewPage projectId={page.params.id ?? ''} {baseHref} />
