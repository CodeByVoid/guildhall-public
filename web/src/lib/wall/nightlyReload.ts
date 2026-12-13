// Nightly 04:00 hub-local clean reload scheduler for long-running web wall kiosks
// (WP-311, Dev Plan §12.7, §12.8; Master Plan C33).
//
// Keeps multi-day Chrome kiosk memory flat (<= 300 MB) and cleanly ends automatic evening
// ambient mode at 04:00 local time. Fixed clock time — completely independent of the
// configurable exclusive heavy-job window.

import { parseHHMM, WALL_NIGHTLY_RELOAD_TIME } from './types';

export interface NightlyReloadOptions {
  /** Fixed local clock time in HH:MM (default `04:00`). */
  readonly targetHHMM?: string;
  /** Minimum delay guard in ms to prevent reload loops right after 04:00 (default 1_000 ms). */
  readonly minGuardMs?: number;
  /** Injectable clock returning current Date or Unix ms (defaults to `() => Date.now()`). */
  readonly now?: () => Date | number;
  /** Injectable timeout scheduler (defaults to `globalThis.setTimeout`). */
  readonly setTimeoutFn?: (fn: () => void, ms: number) => ReturnType<typeof setTimeout>;
  /** Injectable timeout canceller (defaults to `globalThis.clearTimeout`). */
  readonly clearTimeoutFn?: (id: ReturnType<typeof setTimeout>) => void;
  /** Reload callback (defaults to `() => globalThis.location?.reload()`). */
  readonly onReload?: () => void;
}

export interface NightlyReloadHandle {
  readonly scheduledForMs: number;
  readonly delayMs: number;
  readonly cancelled: boolean;
  cancel(): void;
}

/**
 * Compute milliseconds from `nowInput` until the next occurrence of `targetHHMM` (default `04:00`)
 * in local time, advancing to tomorrow if today's slot is in the past or within `minGuardMs`.
 */
export function computeMsUntilNightlyReload(
  nowInput: Date | number,
  targetHHMM: string = WALL_NIGHTLY_RELOAD_TIME,
  minGuardMs = 1_000
): { readonly delayMs: number; readonly scheduledForMs: number } {
  const base = nowInput instanceof Date ? new Date(nowInput.getTime()) : new Date(nowInput);
  const parsedMin = parseHHMM(targetHHMM) ?? parseHHMM(WALL_NIGHTLY_RELOAD_TIME) ?? 240;
  const targetH = Math.floor(parsedMin / 60);
  const targetM = parsedMin % 60;

  const target = new Date(base.getTime());
  target.setHours(targetH, targetM, 0, 0);

  const guard = Math.max(1, minGuardMs);
  if (target.getTime() - base.getTime() < guard) {
    target.setDate(target.getDate() + 1);
    target.setHours(targetH, targetM, 0, 0);
  }

  return {
    delayMs: target.getTime() - base.getTime(),
    scheduledForMs: target.getTime()
  };
}

/**
 * Schedule a one-shot clean browser reload at the next `04:00` local time.
 * Injectable clock and timers allow deterministic Vitest verification.
 */
export function scheduleNightlyReload(options: NightlyReloadOptions = {}): NightlyReloadHandle {
  const nowFn = options.now ?? (() => Date.now());
  const setTimer = options.setTimeoutFn ?? ((fn, ms) => globalThis.setTimeout(fn, ms));
  const clearTimer = options.clearTimeoutFn ?? ((id) => globalThis.clearTimeout(id));
  const onReload =
    options.onReload ??
    (() => {
      if (typeof globalThis.location !== 'undefined' && typeof globalThis.location.reload === 'function') {
        globalThis.location.reload();
      }
    });

  const { delayMs, scheduledForMs } = computeMsUntilNightlyReload(
    nowFn(),
    options.targetHHMM ?? WALL_NIGHTLY_RELOAD_TIME,
    options.minGuardMs ?? 1_000
  );

  let cancelled = false;
  let timerId: ReturnType<typeof setTimeout> | null = setTimer(() => {
    timerId = null;
    if (cancelled) return;
    onReload();
  }, delayMs);

  return {
    scheduledForMs,
    delayMs,
    get cancelled(): boolean {
      return cancelled;
    },
    cancel(): void {
      if (cancelled) return;
      cancelled = true;
      if (timerId !== null) {
        clearTimer(timerId);
        timerId = null;
      }
    }
  };
}
