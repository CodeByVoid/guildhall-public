<script lang="ts">
  // `/wall/` — Read-only TV Web Wall kiosk route (WP-311, Dev Plan §12.4).
  // Cleanly route-split so the Canvas 2D wall runtime adds ZERO weight to the H5 shell.
  import WallView from '$lib/wall/WallView.svelte';
</script>

<WallView />
