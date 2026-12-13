<script lang="ts">
  import { resolve } from '$app/paths';
  import { page } from '$app/state';
  import TeamDashboardPage from '$lib/pages/TeamDashboardPage.svelte';

  const baseHref = resolve('/').replace(/\/$/, '');
  let date = $derived(page.url.searchParams.get('date') ?? '');
  let person = $derived(page.url.searchParams.get('person') ?? '');
  let project = $derived(page.url.searchParams.get('project') ?? '');
</script>

<TeamDashboardPage initialDate={date} initialPerson={person} initialProject={project} {baseHref} />
