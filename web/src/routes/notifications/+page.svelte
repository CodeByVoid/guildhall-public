<script lang="ts">
  import { resolve } from '$app/paths';
  import NotificationsPage from '$lib/pages/NotificationsPage.svelte';
  const baseHref = resolve('/').replace(/\/$/, '');
</script>

<NotificationsPage {baseHref} />
