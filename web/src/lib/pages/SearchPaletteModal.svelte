<script lang="ts">
  // Lazy-loaded P16 Search & Command Palette modal overlay (opened via Cmd/Ctrl+K or header button).
  import SearchPage from './SearchPage.svelte';
  import './styles.css';

  interface Props {
    baseHref?: string;
    onClose: () => void;
    onNavigate?: (href: string) => void;
  }

  let { baseHref = '', onClose, onNavigate }: Props = $props();

  function handleKeydown(ev: KeyboardEvent): void {
    if (ev.key === 'Escape') {
      ev.preventDefault();
      onClose();
    }
  }
</script>

<svelte:window onkeydown={handleKeydown} />

<div
  class="gh-modal-backdrop"
  role="presentation"
  onclick={(e) => {
    if (e.target === e.currentTarget) onClose();
  }}
  data-testid="search-palette-modal"
>
  <div class="gh-modal" role="dialog" aria-modal="true" aria-label="Search">
    <SearchPage modalMode={true} {baseHref} {onClose} {onNavigate} />
  </div>
</div>
