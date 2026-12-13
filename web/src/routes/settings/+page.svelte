<script lang="ts">
  import { resolve } from '$app/paths';
  import SettingsPage from '$lib/pages/SettingsPage.svelte';
  const baseHref = resolve('/').replace(/\/$/, '');
</script>

<SettingsPage {baseHref} />
