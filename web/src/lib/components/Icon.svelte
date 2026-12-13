<script lang="ts">
  import { GUILD_ICON_META, type GuildIconName } from '$lib/tokens';

  interface Props {
    name: GuildIconName;
    size?: 'sm' | 'md' | 'lg';
    label?: string;
    class?: string;
  }

  let { name, size = 'md', label = '', class: className = '' }: Props = $props();

  let symbolId = $derived(GUILD_ICON_META[name].symbolId);
</script>

<svg
  class="gh-icon gh-icon--{size} {className}"
  viewBox="0 0 24 24"
  fill="none"
  stroke="currentColor"
  stroke-width="1.75"
  stroke-linecap="round"
  stroke-linejoin="round"
  aria-hidden={label ? undefined : 'true'}
  aria-label={label || undefined}
  role={label ? 'img' : undefined}
>
  <use href="#{symbolId}" />
</svg>

<style>
  .gh-icon {
    display: inline-block;
    flex-shrink: 0;
    vertical-align: middle;
  }

  .gh-icon--sm {
    width: var(--gh-space-s4);
    height: var(--gh-space-s4);
  }

  .gh-icon--md {
    width: var(--gh-space-s5);
    height: var(--gh-space-s5);
  }

  .gh-icon--lg {
    width: var(--gh-space-s6);
    height: var(--gh-space-s6);
  }
</style>
