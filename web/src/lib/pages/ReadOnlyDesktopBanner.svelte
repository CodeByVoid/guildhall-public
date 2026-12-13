<script lang="ts">
  // Shared Level-R "Continue in the desktop app" / "请在桌面端继续" banner (Dev Plan §11.1, §14.1, WP-162).
  // Zero-proto lightweight component using only generated `--gh-*` design tokens.

  import { localeStore } from '$lib/l10n';
  import { detectFeishuEnvironment } from '$lib/net';
  import Icon from '$lib/components/Icon.svelte';
  import { copyOf } from './copy';
  import './styles.css';

  interface Props {
    hint?: string;
    desktopUrl?: string;
    badge?: string;
  }

  let { hint, desktopUrl, badge }: Props = $props();

  let locale = $derived($localeStore);
  let inFeishu = $derived(detectFeishuEnvironment().isFeishuWebview);
  let resolvedHint = $derived(hint || copyOf(locale, 'desktopOnlyHint'));
</script>

<aside
  class="gh-card gh-card--info gh-desktop-banner"
  role="note"
  data-testid="continue-desktop-banner"
>
  <div class="gh-row gh-row--between">
    <div class="gh-row">
      <Icon name="hub-status" size="sm" />
      <strong data-testid="continue-desktop-text">{copyOf(locale, 'continueInDesktopApp')}</strong>
      <span class="gh-chip">{badge || copyOf(locale, 'readOnlyModeBadge')}</span>
    </div>

    {#if desktopUrl && !inFeishu}
      <a class="gh-btn gh-btn--sm" href={desktopUrl} data-testid="open-desktop-link">
        {copyOf(locale, 'openDesktopAppLink')}
      </a>
    {/if}
  </div>
  <p class="gh-meta gh-desktop-banner__hint">{resolvedHint}</p>
</aside>

<style>
  .gh-desktop-banner__hint {
    margin: 0;
  }
</style>
