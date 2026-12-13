<script lang="ts">
  import { resolve } from '$app/paths';
  import BuildWorkspacePage from '$lib/pages/BuildWorkspacePage.svelte';

  const baseHref = resolve('/').replace(/\/$/, '');
</script>

<BuildWorkspacePage {baseHref} />
