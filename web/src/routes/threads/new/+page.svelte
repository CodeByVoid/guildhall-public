<script lang="ts">
  import { goto } from '$app/navigation';
  import { resolve } from '$app/paths';
  import { page } from '$app/state';
  import NewThreadPage from '$lib/pages/NewThreadPage.svelte';
  const baseHref = resolve('/').replace(/\/$/, '');

  let initialProjectId = $derived(page.url.searchParams.get('project') ?? '');
  let initialTitle = $derived(page.url.searchParams.get('title') ?? '');
</script>

<NewThreadPage
  {initialProjectId}
  {initialTitle}
  {baseHref}
  onCreated={(th) => {
    void goto(`${baseHref}/threads/${th.id}`);
  }}
/>
