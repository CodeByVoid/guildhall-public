<script lang="ts">
  import { page } from '$app/state';
  import LedgerPage from '$lib/pages/LedgerPage.svelte';

  let tab = $derived<'mine' | 'team'>(
    page.url.searchParams.get('tab') === 'team' ? 'team' : 'mine'
  );
</script>

<LedgerPage initialTab={tab} />
