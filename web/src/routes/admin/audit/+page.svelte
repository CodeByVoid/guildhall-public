<script lang="ts">
  import { page } from '$app/state';
  import AdminAuditPage from '$lib/pages/AdminAuditPage.svelte';

  let actor = $derived(page.url.searchParams.get('actor') ?? '');
  let action = $derived(page.url.searchParams.get('action') ?? '');
</script>

<AdminAuditPage initialActor={actor} initialAction={action} />
