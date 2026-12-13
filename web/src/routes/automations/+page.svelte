<script lang="ts">
  import { resolve } from '$app/paths';
  import AutomationsPage from '$lib/pages/AutomationsPage.svelte';

  const baseHref = resolve('/').replace(/\/$/, '');
</script>

<AutomationsPage {baseHref} />
