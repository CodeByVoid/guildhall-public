// Reactive HubStatusStore driving the global header status indicator and window banner
// (Dev Plan §2.4, §2.7, §7.13, R48).
// - Hidden when healthy (no reserved space)
// - Synthesizes `DEGRADED_KIND_HUB_UNREACHABLE` when stream is down > 10 s
// - `window_active` shown only to affected members or admins
// - 10 s clear debounce to prevent flicker (§7.13)
// - Priority order: hub_unreachable -> on_battery -> memory_pressure -> disk_low -> queue_paused -> window_active

import { writable, type Readable } from 'svelte/store';
import type { HubStatus } from '$lib/gen/guildhall/v1/hubstatus_pb';
import {
  DEGRADED_KIND_NAMES,
  degradedPriority,
  hubStatusFromProto,
  sortDegradedKinds,
  type DegradedReasonState,
  type HeaderIndicatorState,
  type HubStatusState
} from './hubStatusModel';

export const UNREACHABLE_THRESHOLD_MS = 10_000;
export const CLEAR_DEBOUNCE_MS = 10_000;
export const WINDOW_BEFORE_BANNER_MS = 30 * 60_000;

export interface StreamStatusInput {
  readonly connected: boolean;
  readonly disconnectedSince: number | null;
  readonly nextRetryAt: number | null;
  readonly serverTimeOffsetMs?: number;
}

export interface WindowBannerInfo {
  readonly phase: 'before' | 'during';
  readonly start: string;
  readonly end: string;
  readonly targetAt: number | null;
  readonly remainingMs: number | null;
  readonly manual: boolean;
  readonly manualBy: string;
  readonly manualAt: number | null;
}

export interface HubStatusStoreSnapshot {
  readonly status: HubStatusState | null;
  readonly activeReasons: readonly DegradedReasonState[];
  readonly indicator: HeaderIndicatorState;
  readonly windowBanner: WindowBannerInfo | null;
  readonly retryInSeconds: number | null;
  readonly serverTimeOffsetMs: number;
  readonly isAdmin: boolean;
  readonly sheetOpen: boolean;
}

export interface HubStatusStoreOptions {
  unreachableThresholdMs?: number;
  clearDebounceMs?: number;
  now?: () => number;
}

export interface HubStatusStore extends Readable<HubStatusStoreSnapshot> {
  applyHubStatusProto(status: HubStatus): void;
  applyHubStatusState(status: HubStatusState | null): void;
  setConnectionState(conn: StreamStatusInput): void;
  setIsAdmin(isAdmin: boolean): void;
  setSheetOpen(open: boolean): void;
  toggleSheet(): void;
  tick(): void;
  reset(): void;
  dispose(): void;
}

export function createHubStatusStore(options: HubStatusStoreOptions = {}): HubStatusStore {
  const unreachableThresholdMs = options.unreachableThresholdMs ?? UNREACHABLE_THRESHOLD_MS;
  const clearDebounceMs = options.clearDebounceMs ?? CLEAR_DEBOUNCE_MS;
  const now = options.now ?? (() => Date.now());

  let hubStatus: HubStatusState | null = null;
  let conn: StreamStatusInput = {
    connected: true,
    disconnectedSince: null,
    nextRetryAt: null,
    serverTimeOffsetMs: 0
  };
  let isAdmin = false;
  let sheetOpen = false;
  let lastVisibleSnapshot: {
    indicator: HeaderIndicatorState;
    reasons: DegradedReasonState[];
    clearedAt: number;
  } | null = null;
  let clearTimer: ReturnType<typeof setTimeout> | null = null;
  let unreachableTimer: ReturnType<typeof setTimeout> | null = null;

  const inner = writable<HubStatusStoreSnapshot>(computeSnapshot());

  function cancelClearTimer(): void {
    if (clearTimer !== null) {
      clearTimeout(clearTimer);
      clearTimer = null;
    }
  }

  function cancelUnreachableTimer(): void {
    if (unreachableTimer !== null) {
      clearTimeout(unreachableTimer);
      unreachableTimer = null;
    }
  }

  function computeRawReasons(currentMs: number): DegradedReasonState[] {
    const out: DegradedReasonState[] = [];
    const seen = new Set<string>();

    // Client-computed `hub_unreachable` after > 10 s disconnected (§2.4, §7.13).
    if (
      !conn.connected &&
      conn.disconnectedSince !== null &&
      currentMs - conn.disconnectedSince >= unreachableThresholdMs
    ) {
      out.push({
        kind: DEGRADED_KIND_NAMES.HUB_UNREACHABLE,
        since: conn.disconnectedSince,
        expected_until: conn.nextRetryAt,
        expected_duration_s: null,
        params: {}
      });
      seen.add(DEGRADED_KIND_NAMES.HUB_UNREACHABLE);
    }

    if (hubStatus) {
      const affectsMe = new Set(hubStatus.affects_me);
      for (const r of hubStatus.degraded) {
        if (!r.kind || r.kind === DEGRADED_KIND_NAMES.UNSPECIFIED || seen.has(r.kind)) continue;
        // §7.13: `window_active` shown only to affected members and admins.
        if (
          r.kind === DEGRADED_KIND_NAMES.WINDOW_ACTIVE &&
          !isAdmin &&
          !affectsMe.has(DEGRADED_KIND_NAMES.WINDOW_ACTIVE)
        ) {
          continue;
        }
        seen.add(r.kind);
        out.push(r);
      }
    }

    out.sort((a, b) => degradedPriority(a.kind) - degradedPriority(b.kind));
    return out;
  }

  function computeWindowBanner(currentMs: number): WindowBannerInfo | null {
    const win = hubStatus?.window;
    if (!hubStatus || !win || !win.enabled || !win.effective) return null;
    const affectsWindow = hubStatus.affects_me.includes(DEGRADED_KIND_NAMES.WINDOW_ACTIVE);
    if (!affectsWindow) return null;

    const serverNow = currentMs + (conn.serverTimeOffsetMs ?? 0);
    if (win.active) {
      const remaining = win.next_end_at !== null ? Math.max(0, win.next_end_at - serverNow) : null;
      return {
        phase: 'during',
        start: win.start,
        end: win.end,
        targetAt: win.next_end_at,
        remainingMs: remaining,
        manual: win.manual,
        manualBy: win.manual_by,
        manualAt: win.manual_at
      };
    }

    if (win.next_start_at !== null) {
      const untilStart = win.next_start_at - serverNow;
      if (untilStart > 0 && untilStart <= WINDOW_BEFORE_BANNER_MS) {
        return {
          phase: 'before',
          start: win.start,
          end: win.end,
          targetAt: win.next_start_at,
          remainingMs: untilStart,
          manual: false,
          manualBy: '',
          manualAt: null
        };
      }
    }

    return null;
  }

  function computeSnapshot(): HubStatusStoreSnapshot {
    const currentMs = now();
    const rawReasons = computeRawReasons(currentMs);
    const affectsMe = hubStatus ? sortDegradedKinds(hubStatus.affects_me) : [];
    const retryInSeconds =
      !conn.connected && conn.nextRetryAt !== null
        ? Math.max(1, Math.ceil((conn.nextRetryAt - currentMs) / 1000))
        : null;

    let activeReasons = rawReasons;
    let indicator: HeaderIndicatorState;

    if (rawReasons.length > 0) {
      cancelClearTimer();
      indicator = {
        visible: true,
        primary_kind: rawReasons[0].kind,
        extra_count: rawReasons.length - 1,
        affects_me: affectsMe
      };
      lastVisibleSnapshot = {
        indicator,
        reasons: rawReasons,
        clearedAt: 0
      };
    } else if (lastVisibleSnapshot && clearDebounceMs > 0) {
      if (lastVisibleSnapshot.clearedAt === 0) {
        lastVisibleSnapshot.clearedAt = currentMs;
        cancelClearTimer();
        clearTimer = setTimeout(() => {
          clearTimer = null;
          lastVisibleSnapshot = null;
          emit();
        }, clearDebounceMs);
      }
      if (currentMs - lastVisibleSnapshot.clearedAt < clearDebounceMs) {
        activeReasons = lastVisibleSnapshot.reasons;
        indicator = lastVisibleSnapshot.indicator;
      } else {
        lastVisibleSnapshot = null;
        indicator = {
          visible: false,
          primary_kind: '',
          extra_count: 0,
          affects_me: affectsMe
        };
      }
    } else {
      lastVisibleSnapshot = null;
      indicator = {
        visible: false,
        primary_kind: '',
        extra_count: 0,
        affects_me: affectsMe
      };
    }

    return {
      status: hubStatus,
      activeReasons,
      indicator,
      windowBanner: computeWindowBanner(currentMs),
      retryInSeconds,
      serverTimeOffsetMs: conn.serverTimeOffsetMs ?? 0,
      isAdmin,
      sheetOpen: indicator.visible ? sheetOpen : false
    };
  }

  function emit(): void {
    inner.set(computeSnapshot());
  }

  return {
    subscribe: inner.subscribe,
    applyHubStatusProto(status: HubStatus): void {
      hubStatus = hubStatusFromProto(status);
      emit();
    },
    applyHubStatusState(status: HubStatusState | null): void {
      hubStatus = status;
      emit();
    },
    setConnectionState(nextConn: StreamStatusInput): void {
      conn = nextConn;
      cancelUnreachableTimer();
      if (!conn.connected && conn.disconnectedSince !== null) {
        const remaining = unreachableThresholdMs - (now() - conn.disconnectedSince);
        if (remaining > 0) {
          unreachableTimer = setTimeout(() => {
            unreachableTimer = null;
            emit();
          }, remaining);
        }
      }
      emit();
    },
    setIsAdmin(admin: boolean): void {
      isAdmin = admin;
      emit();
    },
    setSheetOpen(open: boolean): void {
      sheetOpen = open;
      emit();
    },
    toggleSheet(): void {
      sheetOpen = !sheetOpen;
      emit();
    },
    tick(): void {
      emit();
    },
    reset(): void {
      cancelClearTimer();
      cancelUnreachableTimer();
      hubStatus = null;
      lastVisibleSnapshot = null;
      sheetOpen = false;
      conn = { connected: true, disconnectedSince: null, nextRetryAt: null, serverTimeOffsetMs: 0 };
      emit();
    },
    dispose(): void {
      cancelClearTimer();
      cancelUnreachableTimer();
    }
  };
}

export const hubStatusStore = createHubStatusStore();
