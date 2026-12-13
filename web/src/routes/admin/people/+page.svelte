<script lang="ts">
  import { page } from '$app/state';
  import type { AdminPeopleTab } from '$lib/net';
  import AdminPeoplePage from '$lib/pages/AdminPeoplePage.svelte';

  const validTabs = new Set<AdminPeopleTab>([
    'members',
    'roles',
    'onduty',
    'handovers',
    'policies',
    'providers',
    'signing',
    'budgets'
  ]);

  let tab = $derived.by((): AdminPeopleTab => {
    const raw = page.url.searchParams.get('tab');
    return raw && validTabs.has(raw as AdminPeopleTab) ? (raw as AdminPeopleTab) : 'members';
  });
</script>

<AdminPeoplePage initialTab={tab} />
