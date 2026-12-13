<script lang="ts">
  import { resolve } from '$app/paths';
  import InboxPage from '$lib/pages/InboxPage.svelte';
  const baseHref = resolve('/').replace(/\/$/, '');
</script>

<InboxPage {baseHref} />
