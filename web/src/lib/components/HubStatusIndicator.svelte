<script lang="ts">
  // Global header hub status indicator (Dev Plan §7.13, R48).
  // - Hidden when healthy (renders zero DOM nodes so header never jumps)
  // - Shows highest-priority degraded reason chip with icon + text (never colour alone)
  // - Tap/click opens detail sheet with what is happening, expected duration, and what you can do
  // - Zero hardcoded window times; always reads configured {start}/{end} and computed {countdown}

  import {
    formatClockTime,
    formatCountdown,
    localeStore,
    tStore,
    type Locale
  } from '$lib/l10n';
  import {
    DEGRADED_KIND_NAMES,
    hubStatusStore,
    type DegradedReasonState,
    type HubStatusStore
  } from '$lib/state';
  import type { GuildIconName } from '$lib/tokens';
  import Icon from './Icon.svelte';

  interface Props {
    store?: HubStatusStore;
    adminHref?: string;
    onOpenAdmin?: () => void;
  }

  let { store = hubStatusStore, adminHref = '/admin', onOpenAdmin }: Props = $props();

  let snap = $derived($store);
  let locale = $derived($localeStore);
  let t = $derived($tStore);

  // Refresh countdown while sheet or active window chip is visible.
  $effect(() => {
    if (!snap.indicator.visible) return;
    const hasCountdown =
      snap.indicator.primary_kind === DEGRADED_KIND_NAMES.HUB_UNREACHABLE ||
      snap.indicator.primary_kind === DEGRADED_KIND_NAMES.WINDOW_ACTIVE ||
      snap.sheetOpen;
    if (!hasCountdown) return;
    const id = setInterval(() => store.tick(), 1000);
    return () => clearInterval(id);
  });

  function isCriticalKind(kind: string): boolean {
    return (
      kind === DEGRADED_KIND_NAMES.HUB_UNREACHABLE ||
      kind === DEGRADED_KIND_NAMES.ON_BATTERY ||
      kind === DEGRADED_KIND_NAMES.DISK_LOW
    );
  }

  function iconForKind(kind: string): GuildIconName {
    switch (kind) {
      case DEGRADED_KIND_NAMES.HUB_UNREACHABLE:
        return 'alert-critical';
      case DEGRADED_KIND_NAMES.ON_BATTERY:
        return 'ups-battery';
      case DEGRADED_KIND_NAMES.MEMORY_PRESSURE:
        return 'alert-warning';
      case DEGRADED_KIND_NAMES.DISK_LOW:
        return 'alert-critical';
      case DEGRADED_KIND_NAMES.QUEUE_PAUSED:
        return 'build-queue';
      case DEGRADED_KIND_NAMES.WINDOW_ACTIVE:
        return 'exclusive-window';
      default:
        return 'hub-status';
    }
  }

  function windowEndLabel(loc: Locale): string {
    const win = snap.status?.window;
    if (win?.end) return win.end;
    if (win?.next_end_at) return formatClockTime(win.next_end_at, loc);
    return '—';
  }

  function chipLabel(kind: string, loc: Locale): string {
    switch (kind) {
      case DEGRADED_KIND_NAMES.HUB_UNREACHABLE:
        return t('hub.status.unreachable.chip');
      case DEGRADED_KIND_NAMES.ON_BATTERY:
        return t('hub.status.battery.chip');
      case DEGRADED_KIND_NAMES.MEMORY_PRESSURE:
        return t('hub.status.memory.chip');
      case DEGRADED_KIND_NAMES.DISK_LOW:
        return t('hub.status.disk.chip');
      case DEGRADED_KIND_NAMES.QUEUE_PAUSED:
        return t('hub.status.queuePaused.chip');
      case DEGRADED_KIND_NAMES.WINDOW_ACTIVE:
        return t('hub.status.window.chip', { end: windowEndLabel(loc) });
      default:
        return t('hub.status.unreachable.chip');
    }
  }

  interface ReasonCopy {
    readonly title: string;
    readonly body: string;
    readonly duration: string;
    readonly action: string;
    readonly icon: GuildIconName;
    readonly critical: boolean;
  }

  function describeReason(reason: DegradedReasonState, loc: Locale): ReasonCopy {
    const icon = iconForKind(reason.kind);
    const critical = isCriticalKind(reason.kind);

    switch (reason.kind) {
      case DEGRADED_KIND_NAMES.HUB_UNREACHABLE:
        return {
          title: t('hub.status.unreachable.title'),
          body: t('hub.status.unreachable.body'),
          duration:
            snap.retryInSeconds !== null
              ? t('hub.status.unreachable.retry', { s: snap.retryInSeconds })
              : t('hub.status.unreachable'),
          action: t('hub.status.unreachable.action'),
          icon,
          critical
        };

      case DEGRADED_KIND_NAMES.ON_BATTERY: {
        const mins = snap.status?.ups?.minutes_left ?? 0;
        return {
          title: t('hub.status.battery.title'),
          body: t('hub.status.battery.body'),
          duration: mins > 0 ? t('hub.status.battery.duration', { minutes: mins }) : '',
          action: t('hub.status.battery.action'),
          icon,
          critical
        };
      }

      case DEGRADED_KIND_NAMES.MEMORY_PRESSURE:
        return {
          title: t('hub.status.memory.title'),
          body: t('hub.status.memory.body'),
          duration: t('hub.status.memory.duration'),
          action: t('hub.status.memory.action'),
          icon,
          critical
        };

      case DEGRADED_KIND_NAMES.DISK_LOW: {
        const nextCleanup = reason.params.next_cleanup_time || '';
        return {
          title: t('hub.status.disk.title'),
          body: t('hub.status.disk.body'),
          duration: nextCleanup ? t('hub.status.disk.duration', { time: nextCleanup }) : '',
          action: t('hub.status.disk.action'),
          icon,
          critical
        };
      }

      case DEGRADED_KIND_NAMES.QUEUE_PAUSED: {
        const name = snap.status?.queue?.paused_by || reason.params.name || 'Admin';
        const pausedAt = snap.status?.queue?.paused_at;
        const time = pausedAt ? formatClockTime(pausedAt, loc) : reason.params.time || '—';
        return {
          title: t('hub.status.queuePaused.title', { name, time }),
          body: t('hub.status.queuePaused.body', { name, time }),
          duration: t('hub.status.queuePaused.duration'),
          action: t('hub.status.queuePaused.action', { name }),
          icon,
          critical
        };
      }

      case DEGRADED_KIND_NAMES.WINDOW_ACTIVE: {
        const end = windowEndLabel(loc);
        const win = snap.status?.window;
        const serverNow = Date.now() + snap.serverTimeOffsetMs;
        const remainingMs =
          win?.next_end_at != null ? Math.max(0, win.next_end_at - serverNow) : null;
        const countdown = remainingMs !== null ? formatCountdown(remainingMs, loc) : '';
        const duration =
          win?.manual && win.manual_by && win.manual_at
            ? t('hub.status.window.manual', {
                name: win.manual_by,
                time: formatClockTime(win.manual_at, loc),
                end
              })
            : countdown
              ? t('hub.status.window.countdown', { countdown })
              : '';
        return {
          title: t('hub.status.window.title'),
          body: t('hub.status.window.body', { end }),
          duration,
          action: t('hub.status.window.action', { end }),
          icon,
          critical
        };
      }

      default:
        return {
          title: chipLabel(reason.kind, loc),
          body: '',
          duration: '',
          action: '',
          icon,
          critical
        };
    }
  }

  let primaryChip = $derived(
    snap.indicator.visible ? chipLabel(snap.indicator.primary_kind, locale) : ''
  );
  let primaryCritical = $derived(isCriticalKind(snap.indicator.primary_kind));
</script>

{#if snap.indicator.visible}
  <div class="gh-hub-status" role="status" aria-live="polite">
    <button
      type="button"
      class="gh-hub-status__chip"
      class:gh-hub-status__chip--critical={primaryCritical}
      aria-expanded={snap.sheetOpen}
      aria-label={t('hub.status.a11y', { chip: primaryChip })}
      onclick={() => store.toggleSheet()}
    >
      <Icon name={iconForKind(snap.indicator.primary_kind)} size="sm" />
      <span class="gh-hub-status__label">{primaryChip}</span>
      {#if snap.indicator.extra_count > 0}
        <span class="gh-hub-status__more">{t('hub.status.more', { n: snap.indicator.extra_count })}</span>
      {/if}
    </button>

    {#if snap.sheetOpen}
      <div
        class="gh-hub-status__sheet"
        role="dialog"
        aria-label={primaryChip}
      >
        <div class="gh-hub-status__sheet-header">
          <span class="gh-hub-status__sheet-title">{primaryChip}</span>
          <button
            type="button"
            class="gh-hub-status__close"
            onclick={() => store.setSheetOpen(false)}
          >
            {t('common.close')}
          </button>
        </div>

        <ul class="gh-hub-status__reasons">
          {#each snap.activeReasons as reason (reason.kind)}
            {@const copy = describeReason(reason, locale)}
            <li
              class="gh-hub-status__reason"
              class:gh-hub-status__reason--critical={copy.critical}
            >
              <div class="gh-hub-status__reason-head">
                <Icon name={copy.icon} size="sm" />
                <strong>{copy.title}</strong>
              </div>
              {#if copy.body}
                <p class="gh-hub-status__reason-body">{copy.body}</p>
              {/if}
              {#if copy.duration}
                <p class="gh-hub-status__reason-duration">{copy.duration}</p>
              {/if}
              {#if copy.action}
                <p class="gh-hub-status__reason-action">{copy.action}</p>
              {/if}
            </li>
          {/each}
        </ul>

        {#if snap.isAdmin}
          <div class="gh-hub-status__sheet-footer">
            {#if onOpenAdmin}
              <button type="button" class="gh-hub-status__admin-link" onclick={onOpenAdmin}>
                {t('hub.status.openAdmin')}
              </button>
            {:else}
              <a class="gh-hub-status__admin-link" href={adminHref} onclick={() => store.setSheetOpen(false)}>
                {t('hub.status.openAdmin')}
              </a>
            {/if}
          </div>
        {/if}
      </div>
    {/if}
  </div>
{/if}

<style>
  .gh-hub-status {
    position: relative;
    display: inline-flex;
    align-items: center;
  }

  .gh-hub-status__chip {
    display: inline-flex;
    align-items: center;
    gap: var(--gh-space-s1);
    padding: var(--gh-space-s1) var(--gh-space-s3);
    border-radius: var(--gh-radius-pill);
    border: 1px solid var(--gh-color-status-warning-border);
    background: var(--gh-color-status-warning-tint);
    color: var(--gh-color-status-warning);
    font-family: var(--gh-font-sans);
    font-size: var(--gh-type-label-size);
    line-height: var(--gh-type-label-line-height);
    font-weight: var(--gh-type-label-weight);
    cursor: pointer;
    transition: opacity var(--gh-duration-status-appear) var(--gh-ease-standard);
  }

  .gh-hub-status__chip--critical {
    border-color: var(--gh-color-status-critical-border);
    background: var(--gh-color-status-critical-tint);
    color: var(--gh-color-status-critical);
  }

  .gh-hub-status__label {
    white-space: nowrap;
  }

  .gh-hub-status__more {
    font-size: var(--gh-type-micro-size);
    line-height: var(--gh-type-micro-line-height);
    font-weight: var(--gh-font-weight-semibold);
    padding: 0 var(--gh-space-s1);
    border-radius: var(--gh-radius-tag);
    background: var(--gh-color-surface-elevated);
  }

  .gh-hub-status__sheet {
    position: absolute;
    top: calc(100% + var(--gh-space-s2));
    right: 0;
    z-index: 40;
    width: min(360px, calc(100vw - var(--gh-space-s8)));
    background: var(--gh-color-surface-elevated);
    border: 1px solid var(--gh-color-border-default);
    border-radius: var(--gh-radius-modal);
    box-shadow: var(--gh-shadow-lg);
    padding: var(--gh-space-s4);
    color: var(--gh-color-text-primary);
  }

  .gh-hub-status__sheet-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--gh-space-s2);
    margin-bottom: var(--gh-space-s3);
  }

  .gh-hub-status__sheet-title {
    font-size: var(--gh-type-headline-size);
    line-height: var(--gh-type-headline-line-height);
    font-weight: var(--gh-type-headline-weight);
  }

  .gh-hub-status__close {
    border: 1px solid var(--gh-color-border-default);
    background: var(--gh-color-surface-secondary);
    color: var(--gh-color-text-secondary);
    border-radius: var(--gh-radius-button);
    padding: var(--gh-space-s1) var(--gh-space-s2);
    font-size: var(--gh-type-caption-size);
    cursor: pointer;
  }

  .gh-hub-status__reasons {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s3);
  }

  .gh-hub-status__reason {
    padding: var(--gh-space-s3);
    border-radius: var(--gh-radius-card);
    border: 1px solid var(--gh-color-status-warning-border);
    background: var(--gh-color-status-warning-tint);
  }

  .gh-hub-status__reason--critical {
    border-color: var(--gh-color-status-critical-border);
    background: var(--gh-color-status-critical-tint);
  }

  .gh-hub-status__reason-head {
    display: flex;
    align-items: center;
    gap: var(--gh-space-s2);
    color: var(--gh-color-text-primary);
    font-size: var(--gh-type-label-size);
    margin-bottom: var(--gh-space-s1);
  }

  .gh-hub-status__reason-body,
  .gh-hub-status__reason-duration,
  .gh-hub-status__reason-action {
    margin: var(--gh-space-s1) 0 0;
    font-size: var(--gh-type-body-compact-size);
    line-height: var(--gh-type-body-compact-line-height);
    color: var(--gh-color-text-primary);
  }

  .gh-hub-status__reason-duration {
    color: var(--gh-color-text-secondary);
    font-weight: var(--gh-font-weight-medium);
  }

  .gh-hub-status__sheet-footer {
    margin-top: var(--gh-space-s3);
    padding-top: var(--gh-space-s3);
    border-top: 1px solid var(--gh-color-border-subtle);
    display: flex;
    justify-content: flex-end;
  }

  .gh-hub-status__admin-link {
    display: inline-flex;
    align-items: center;
    padding: var(--gh-space-s2) var(--gh-space-s3);
    border-radius: var(--gh-radius-button);
    border: 1px solid var(--gh-color-brand-primary-border);
    background: var(--gh-color-brand-primary-tint);
    color: var(--gh-color-brand-primary);
    font-size: var(--gh-type-label-size);
    font-weight: var(--gh-font-weight-medium);
    text-decoration: none;
    cursor: pointer;
  }
</style>
