<script lang="ts">
  import { resolve } from '$app/paths';
  import ProjectsPage from '$lib/pages/ProjectsPage.svelte';
  const baseHref = resolve('/').replace(/\/$/, '');
</script>

<ProjectsPage {baseHref} />
