<script lang="ts">
  import { goto } from '$app/navigation';
  import { resolve } from '$app/paths';
  import SearchPage from '$lib/pages/SearchPage.svelte';
  const baseHref = resolve('/').replace(/\/$/, '');
</script>

<SearchPage {baseHref} onNavigate={(href) => void goto(href)} />
