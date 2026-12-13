<script lang="ts">
  import { resolve } from '$app/paths';
  import HomePage from '$lib/pages/HomePage.svelte';
  const baseHref = resolve('/').replace(/\/$/, '');
</script>

<HomePage {baseHref} />
