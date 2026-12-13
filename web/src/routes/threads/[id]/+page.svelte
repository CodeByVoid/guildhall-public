<script lang="ts">
  import { resolve } from '$app/paths';
  import { page } from '$app/state';
  import ThreadPage from '$lib/pages/ThreadPage.svelte';
  const baseHref = resolve('/').replace(/\/$/, '');

  let threadId = $derived(page.params.id ?? '');
  let initialSeq = $derived.by((): number | null => {
    const raw = page.url.searchParams.get('seq');
    if (!raw) return null;
    const parsed = Number(raw);
    return Number.isFinite(parsed) && parsed > 0 ? parsed : null;
  });
</script>

<ThreadPage {threadId} {initialSeq} {baseHref} />
