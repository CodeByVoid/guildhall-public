<script lang="ts">
  import { resolve } from '$app/paths';
  import { page } from '$app/state';
  import BacklogItemPage from '$lib/pages/BacklogItemPage.svelte';
  const baseHref = resolve('/').replace(/\/$/, '');
</script>

<BacklogItemPage itemId={page.params.id ?? ''} {baseHref} />
