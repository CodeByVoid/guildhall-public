<script lang="ts">
  // Full-viewport chrome-less Web TV Wall kiosk view (`/wall/`) (WP-311, Dev Plan §12.4, §12.12,
  // Master Plan C33, R22, R51, D2).
  // Read-only when paired; displays 6-character pairing screen when unpaired; shows friendly
  // 8 GB hub guidance (NEVER raw `wall_on_hub` code) when blocked on an 8 GB hub.

  import { onMount, untrack } from 'svelte';
  import { localeStore, tStore, type Locale } from '$lib/l10n';
  import { themeStore } from '$lib/tokens';
  import { wallCopyOf } from './copy';
  import { WallCanvasRenderer } from './WallCanvasRenderer';
  import { WallController, type WallControllerOptions } from './WallController';
  import type { WallAmbientData, WallQueueRenderInput, WallThreadRenderInput } from './types';

  interface Props {
    /** Optional externally constructed controller (for deterministic tests or custom embedding). */
    controller?: WallController;
    /** Options used if this view constructs its own `WallController`. */
    controllerOptions?: WallControllerOptions;
    /** Optional ambient summary override. */
    ambientData?: WallAmbientData | null;
    /** Optional extended queue override (e.g. next 2 queued jobs). */
    queueOverride?: WallQueueRenderInput | null;
    /** Optional extended threads override. */
    threadsOverride?: readonly WallThreadRenderInput[];
    /** Disable requestAnimationFrame loop in deterministic unit tests. */
    disableRafLoop?: boolean;
  }

  let {
    controller: externalController,
    controllerOptions,
    ambientData = null,
    queueOverride,
    threadsOverride,
    disableRafLoop = false
  }: Props = $props();

  const ownsController = untrack(() => !externalController);
  const ctrl = untrack(
    () =>
      externalController ??
      new WallController({
        initialLocale: localeStore.current(),
        ...controllerOptions
      })
  );

  let snap = $derived($ctrl);
  let t = $derived($tStore);
  let activeLocale = $derived<Locale>(snap.locale);
  let _theme = $derived($themeStore);

  let hostEl = $state<HTMLDivElement | null>(null);
  let canvasEl = $state<HTMLCanvasElement | null>(null);
  let nowTickMs = $state(Date.now());

  const renderer = new WallCanvasRenderer();

  let pairingCountdownText = $derived.by(() => {
    if (!snap.pairingExpiresAt) return '';
    const remSec = Math.max(0, Math.ceil((snap.pairingExpiresAt - nowTickMs) / 1000));
    const mm = Math.floor(remSec / 60);
    const ss = String(remSec % 60).padStart(2, '0');
    return `${mm}:${ss}`;
  });

  function renderFrameOnce(elapsedMs: number): void {
    const canvas = canvasEl;
    const host = hostEl;
    if (!canvas || !host) return;
    const ctx = canvas.getContext('2d');
    if (!ctx) return;

    const cssW = Math.max(640, Math.round(host.clientWidth || window.innerWidth || 1920));
    const cssH = Math.max(360, Math.round(host.clientHeight || window.innerHeight || 1080));
    const dpr = WallCanvasRenderer.computeSafeDpr(window.devicePixelRatio || 1);
    const backingW = Math.round(cssW * dpr);
    const backingH = Math.round(cssH * dpr);

    if (canvas.width !== backingW || canvas.height !== backingH) {
      canvas.width = backingW;
      canvas.height = backingH;
    }

    ctx.save();
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    const cur = ctrl.current();
    renderer.render(ctx, cssW, cssH, {
      state: cur.wallState,
      threadsOverride,
      queueOverride,
      ambientStart: cur.credential?.ambientStart,
      ambientData,
      connectionPhase: cur.phase,
      pulses: cur.pulses,
      nowMs: Date.now(),
      elapsedMs,
      locale: cur.locale
    });
    ctx.restore();
  }

  $effect(() => {
    // Re-sync controller locale if user or environment updates global localeStore.
    const globalLoc = $localeStore;
    if (globalLoc !== snap.locale && !snap.wallState.language) {
      ctrl.setLocale(globalLoc);
    }
  });

  $effect(() => {
    // Trigger an immediate frame redraw on state/mode/theme/locale updates (< 16.7 ms -> well under 2 s).
    void snap.wallState;
    void snap.effectiveMode;
    void snap.phase;
    void snap.locale;
    void _theme;
    if (snap.phase === 'connecting' || snap.phase === 'connected' || snap.phase === 'reconnecting') {
      renderFrameOnce(0);
    }
  });

  onMount(() => {
    if (ownsController) {
      void ctrl.start();
    }

    const countdownInterval = window.setInterval(() => {
      nowTickMs = Date.now();
    }, 1000);

    let rafId = 0;
    let startTs = 0;
    let frameParity = 0;

    const tick = (ts: number) => {
      if (startTs === 0) startTs = ts;
      frameParity = (frameParity + 1) & 1;
      const phase = ctrl.current().phase;
      const isLive = phase === 'connecting' || phase === 'connected' || phase === 'reconnecting';
      if (isLive && (!renderer.isDegraded30fps || frameParity === 0)) {
        renderFrameOnce(ts - startTs);
      }
      rafId = window.requestAnimationFrame(tick);
    };

    if (!disableRafLoop && typeof window.requestAnimationFrame === 'function') {
      rafId = window.requestAnimationFrame(tick);
    }

    const onResize = () => {
      const phase = ctrl.current().phase;
      if (phase === 'connecting' || phase === 'connected' || phase === 'reconnecting') {
        renderFrameOnce(0);
      }
    };
    window.addEventListener('resize', onResize);

    return () => {
      window.clearInterval(countdownInterval);
      window.removeEventListener('resize', onResize);
      if (rafId && typeof window.cancelAnimationFrame === 'function') {
        window.cancelAnimationFrame(rafId);
      }
      if (ownsController) {
        ctrl.dispose();
      }
    };
  });
</script>

<div
  class="gh-wall-viewport"
  bind:this={hostEl}
  data-testid="wall-kiosk-root"
  data-wall-phase={snap.phase}
  data-wall-mode={snap.effectiveMode}
>
  {#if snap.phase === 'hub_blocked' && snap.hubGuidance}
    <section class="gh-wall-card" role="status" data-testid="wall-on-hub-guidance">
      <div class="gh-wall-badge">{wallCopyOf(activeLocale, 'wallTitle')}</div>
      <h1 class="gh-wall-heading">{snap.hubGuidance.title}</h1>
      <p class="gh-wall-body" data-testid="wall-on-hub-body">{snap.hubGuidance.body}</p>

      <div class="gh-wall-options">
        <div class="gh-wall-option">
          <strong>{wallCopyOf(activeLocale, 'onHubOptionAppleTV')}</strong>
        </div>
        <div class="gh-wall-option">
          <strong>{wallCopyOf(activeLocale, 'onHubOptionBrowser')}</strong>
          <code class="gh-wall-url" data-testid="wall-on-hub-url">{snap.hubGuidance.wallUrl}</code>
        </div>
      </div>

      <div class="gh-wall-actions">
        <button
          type="button"
          class="gh-wall-btn"
          data-testid="wall-on-hub-retry"
          onclick={() => void ctrl.enterPairingScreen({ revokedNotice: false })}
        >
          {wallCopyOf(activeLocale, 'onHubRetryCheck')}
        </button>
      </div>
    </section>
  {:else if snap.phase === 'unpaired' || snap.phase === 'revoked'}
    <section class="gh-wall-card" aria-labelledby="wall-pairing-title" data-testid="wall-pairing-screen">
      <div class="gh-wall-header-row">
        <span class="gh-wall-badge">{wallCopyOf(activeLocale, 'wallTitle')}</span>
        <span class="gh-wall-badge gh-wall-badge--muted">{wallCopyOf(activeLocale, 'readOnlyBadge')}</span>
      </div>

      <h1 id="wall-pairing-title" class="gh-wall-heading">
        {wallCopyOf(activeLocale, 'pairingTitle')}
      </h1>

      {#if snap.revokedNotice}
        <div class="gh-wall-alert" role="alert" data-testid="wall-revoked-banner">
          {wallCopyOf(activeLocale, 'pairingRevokedBanner')}
        </div>
      {/if}

      {#if snap.pairingError}
        <div class="gh-wall-alert" role="alert" data-testid="wall-pairing-error">
          {snap.pairingError}
        </div>
      {/if}

      {#if snap.pairingCode}
        <div class="gh-wall-code-box">
          <span class="gh-wall-code-label">{wallCopyOf(activeLocale, 'pairingCodeHeading')}</span>
          <div class="gh-wall-code" data-testid="wall-pairing-code">
            {snap.pairingCode}
          </div>
          {#if pairingCountdownText}
            <span class="gh-wall-code-meta" data-testid="wall-pairing-countdown">
              {wallCopyOf(activeLocale, 'pairingExpiresIn')} {pairingCountdownText}
            </span>
          {/if}
        </div>
      {:else}
        <div class="gh-wall-code-box" data-testid="wall-pairing-offline">
          <span class="gh-wall-code-label">{wallCopyOf(activeLocale, 'pairingCodeHeading')}</span>
          <div class="gh-wall-code" data-testid="wall-pairing-code">—</div>
          <button
            type="button"
            class="gh-wall-btn"
            data-testid="wall-pairing-retry"
            onclick={() => void ctrl.enterPairingScreen({ revokedNotice: snap.revokedNotice })}
          >
            {wallCopyOf(activeLocale, 'onHubRetryCheck')}
          </button>
        </div>
      {/if}

      <p class="gh-wall-hint" data-testid="wall-pairing-hint">{t('wall.pairing.hint')}</p>

      <ol class="gh-wall-steps">
        <li>{wallCopyOf(activeLocale, 'pairingStep1')}</li>
        <li>{wallCopyOf(activeLocale, 'pairingStep2')}</li>
        <li>{wallCopyOf(activeLocale, 'pairingStep3')}</li>
      </ol>

      <div class="gh-wall-meta-row">
        <span>{wallCopyOf(activeLocale, 'pairingHubAddress')}:</span>
        <code class="gh-wall-url">{snap.hubWallUrl}</code>
      </div>
    </section>
  {:else}
    <canvas
      bind:this={canvasEl}
      class="gh-wall-canvas"
      data-testid="wall-canvas"
      aria-label={wallCopyOf(activeLocale, 'wallTitle')}
    ></canvas>
  {/if}
</div>

<style>
  .gh-wall-viewport {
    position: fixed;
    inset: 0;
    width: 100vw;
    height: 100dvh;
    overflow: hidden;
    display: flex;
    align-items: center;
    justify-content: center;
    background: var(--gh-color-surface-canvas);
    color: var(--gh-color-text-primary);
    font-family: var(--gh-font-sans);
  }

  .gh-wall-canvas {
    display: block;
    width: 100%;
    height: 100%;
    pointer-events: none;
    user-select: none;
  }

  .gh-wall-card {
    width: min(760px, calc(100vw - var(--gh-space-s8)));
    padding: var(--gh-space-s8);
    border-radius: var(--gh-radius-modal);
    border: 1px solid var(--gh-color-border-default);
    background: var(--gh-color-surface-primary);
    box-shadow: var(--gh-shadow-lg);
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s4);
  }

  .gh-wall-header-row {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: var(--gh-space-s2);
  }

  .gh-wall-badge {
    display: inline-flex;
    align-items: center;
    width: fit-content;
    padding: var(--gh-space-s1) var(--gh-space-s3);
    border-radius: var(--gh-radius-pill);
    border: 1px solid var(--gh-color-brand-primary-border);
    background: var(--gh-color-brand-primary-tint);
    color: var(--gh-color-brand-primary);
    font-size: var(--gh-type-caption-size);
    line-height: var(--gh-type-caption-line-height);
    font-weight: var(--gh-font-weight-semibold);
  }

  .gh-wall-badge--muted {
    border-color: var(--gh-color-chip-neutral-border);
    background: var(--gh-color-chip-neutral-bg);
    color: var(--gh-color-chip-neutral-text);
  }

  .gh-wall-heading {
    margin: 0;
    font-size: var(--gh-type-display-size);
    line-height: var(--gh-type-display-line-height);
    font-weight: var(--gh-font-weight-bold);
    color: var(--gh-color-text-primary);
  }

  .gh-wall-body,
  .gh-wall-hint {
    margin: 0;
    font-size: var(--gh-type-headline-size);
    line-height: var(--gh-type-headline-line-height);
    color: var(--gh-color-text-secondary);
  }

  .gh-wall-alert {
    padding: var(--gh-space-s3) var(--gh-space-s4);
    border-radius: var(--gh-radius-card);
    border: 1px solid var(--gh-color-status-warning-border);
    background: var(--gh-color-status-warning-tint);
    color: var(--gh-color-status-warning);
    font-size: var(--gh-type-body-size);
    line-height: var(--gh-type-body-line-height);
    font-weight: var(--gh-font-weight-medium);
  }

  .gh-wall-code-box {
    padding: var(--gh-space-s6);
    border-radius: var(--gh-radius-card);
    border: 1px solid var(--gh-color-border-strong);
    background: var(--gh-color-surface-secondary);
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: var(--gh-space-s2);
  }

  .gh-wall-code-label,
  .gh-wall-code-meta {
    font-size: var(--gh-type-caption-size);
    line-height: var(--gh-type-caption-line-height);
    color: var(--gh-color-text-secondary);
  }

  .gh-wall-code {
    font-family: var(--gh-font-mono);
    font-size: clamp(2.5rem, 6vw, 4.5rem);
    line-height: 1.15;
    font-weight: var(--gh-font-weight-bold);
    letter-spacing: 0.32em;
    padding-left: 0.32em;
    color: var(--gh-color-brand-primary);
  }

  .gh-wall-steps {
    margin: 0;
    padding-left: var(--gh-space-s6);
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s2);
    font-size: var(--gh-type-body-size);
    line-height: var(--gh-type-body-line-height);
    color: var(--gh-color-text-primary);
  }

  .gh-wall-options {
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s3);
  }

  .gh-wall-option {
    padding: var(--gh-space-s4);
    border-radius: var(--gh-radius-card);
    border: 1px solid var(--gh-color-border-default);
    background: var(--gh-color-surface-secondary);
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s2);
    font-size: var(--gh-type-body-size);
    line-height: var(--gh-type-body-line-height);
  }

  .gh-wall-meta-row {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--gh-space-s2);
    font-size: var(--gh-type-caption-size);
    line-height: var(--gh-type-caption-line-height);
    color: var(--gh-color-text-secondary);
  }

  .gh-wall-url {
    font-family: var(--gh-font-mono);
    font-size: var(--gh-type-mono-size);
    line-height: var(--gh-type-mono-line-height);
    padding: var(--gh-space-s1) var(--gh-space-s2);
    border-radius: var(--gh-radius-tag);
    background: var(--gh-color-terminal-background);
    color: var(--gh-color-terminal-text);
    word-break: break-all;
  }

  .gh-wall-actions {
    display: flex;
    justify-content: flex-end;
  }

  .gh-wall-btn {
    padding: var(--gh-space-s2) var(--gh-space-s4);
    border-radius: var(--gh-radius-button);
    border: 1px solid var(--gh-color-border-strong);
    background: var(--gh-color-surface-secondary);
    color: var(--gh-color-text-primary);
    font-family: var(--gh-font-sans);
    font-size: var(--gh-type-label-size);
    line-height: var(--gh-type-label-line-height);
    font-weight: var(--gh-font-weight-medium);
    cursor: pointer;
  }
</style>
