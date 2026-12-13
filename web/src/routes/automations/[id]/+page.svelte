<script lang="ts">
  import { resolve } from '$app/paths';
  import { page } from '$app/state';
  import AutomationBuilderPage from '$lib/pages/AutomationBuilderPage.svelte';

  const baseHref = resolve('/').replace(/\/$/, '');
</script>

<AutomationBuilderPage automationId={page.params.id ?? ''} {baseHref} />
