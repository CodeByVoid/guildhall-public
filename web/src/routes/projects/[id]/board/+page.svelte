<script lang="ts">
  import { resolve } from '$app/paths';
  import { page } from '$app/state';
  import ProjectBoardPage from '$lib/pages/ProjectBoardPage.svelte';

  const baseHref = resolve('/').replace(/\/$/, '');
  let cardId = $derived(page.url.searchParams.get('card') || null);
</script>

<ProjectBoardPage projectId={page.params.id ?? ''} highlightedCardId={cardId} {baseHref} />
