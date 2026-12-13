// Lifecycle controller for WP-311 Web Wall (`/wall/`):
//   - Unpaired pairing flow (6-character code, 10-min TTL, auto-refresh)
//   - 8 GB hub `wall_on_hub` detection & friendly guidance (`wall.pair.onHub` / `wall.onHub.guidance`,
//     NEVER displaying raw `wall_on_hub` text to users)
//   - Paired live `wall` stream backed by conformance `WallStore` (`reduceWall`)
//   - Instant `< 2 s` mode switching (`full` / `summary` / `ambient`) via `wall.updated` & `Resync`
//   - Automatic evening `ambient_start` (default `19:00`) -> `04:00` local time check
//   - Instant return to pairing screen on close `4003` / `wall.revoked` (wiping token & cached snapshot)
//   - Nightly `04:00` hub-local clean reload scheduler

import { create } from '@bufbuild/protobuf';
import { get, writable, type Readable } from 'svelte/store';
import { PairWallRequestSchema } from '$lib/gen/guildhall/v1/auth_pb';
import {
  WallMode,
  WallService,
  WallServiceGetSnapshotRequestSchema,
  type WallDevice,
  type WallSnapshot
} from '$lib/gen/guildhall/v1/wall_pb';
import { normalizeLocale, type Locale } from '$lib/l10n';
import { isDeviceRevoked, parseGuildError } from '$lib/net/errors';
import { createIdempotencyKey } from '$lib/net/idempotency';
import { createGuildClient, type GuildClient } from '$lib/net/rpc';
import { StreamClient, type StreamClientOptions, type WebSocketFactory } from '$lib/net/stream';
import type { WallState } from '$lib/state/reducers/wall';
import { formatWallOnHubGuidance, wallCopyOf } from './copy';
import { scheduleNightlyReload, type NightlyReloadHandle } from './nightlyReload';
import { createWallStore, type WallStore } from './WallStore';
import {
  resolveEffectiveWallMode,
  RingBuffer,
  WALL_DEFAULT_AMBIENT_START,
  WALL_MAX_PULSES,
  WALL_NIGHTLY_RELOAD_TIME,
  WALL_PAIRING_ALPHABET,
  WALL_PAIRING_CODE_LENGTH,
  WALL_PAIRING_CODE_TTL_MS,
  type WallConnectionPhase,
  type WallEffectiveMode,
  type WallPulseEvent
} from './types';

export const WALL_CREDENTIAL_STORAGE_KEY = 'guildhall.web.wall.credential';
export const WALL_SNAPSHOT_CACHE_KEY = 'guildhall.web.wall.snapshot';
export const WALL_COOKIE_NAME = 'guildhall_wall_token';

/** Internal wire reason matched programmatically — NEVER rendered to users. */
const WIRE_REASON_WALL_ON_HUB = 'wall_on_hub';

export interface WallCredential {
  readonly wallId: string;
  readonly wallToken: string;
  readonly name: string;
  readonly scope: string;
  readonly mode: WallEffectiveMode;
  readonly ambientStart: string | null;
  readonly language: Locale;
}

export interface WallPairingCodeResult {
  readonly code: string;
  readonly expiresAt: number;
  readonly wallUrl?: string;
  readonly sessionId?: string;
  readonly pollToken?: string;
  readonly pollIntervalMs?: number;
}

export interface WallPairingPollResult {
  readonly status: 'pending' | 'paired' | 'expired';
  readonly code?: string;
  readonly expiresAt?: number;
  readonly wall?: {
    readonly id: string;
    readonly name: string;
    readonly scope: string;
    readonly mode: string;
    readonly ambient_start?: string | null;
    readonly language?: string;
    readonly app_version?: string;
  };
  readonly wallToken?: string;
}

export interface WallOnHubGuidance {
  readonly key: string;
  readonly title: string;
  readonly body: string;
  readonly wallUrl: string;
}

export interface WallControllerSnapshot {
  readonly phase: WallConnectionPhase;
  readonly effectiveMode: WallEffectiveMode;
  readonly configuredMode: WallEffectiveMode;
  readonly credential: WallCredential | null;
  readonly pairingCode: string;
  readonly pairingExpiresAt: number | null;
  readonly pairingError: string;
  readonly revokedNotice: boolean;
  readonly hubGuidance: WallOnHubGuidance | null;
  readonly hubWallUrl: string;
  readonly locale: Locale;
  readonly nightlyReloadAtMs: number | null;
  readonly wallState: WallState;
  readonly pulses: readonly WallPulseEvent[];
}

export interface WallStorageAdapter {
  loadCredential(): WallCredential | null;
  saveCredential(cred: WallCredential): void;
  clearCredential(): void;
  loadSnapshot(): WallState | null;
  saveSnapshot(state: WallState): void;
  clearSnapshot(): void;
}

export interface PairWallSubmitInput {
  readonly pairingCode?: string;
  readonly name?: string;
  readonly scope?: string;
  readonly mode?: WallMode;
  readonly ambientStart?: string | null;
  readonly language?: Locale | string;
}

export interface WallControllerOptions {
  /** Hub origin (e.g. `https://hub.ts.net`), defaults to current browser origin. */
  readonly hubOrigin?: string;
  /** Web wall URL shown in pairing & 8 GB guidance screens. */
  readonly wallUrl?: string;
  readonly appVersion?: string;
  readonly initialLocale?: Locale | string;
  readonly storage?: WallStorageAdapter;
  readonly wallStore?: WallStore;
  /** Optional pairing-code endpoint/provider (defaults to POST /wall/pairing/start on hub). */
  readonly requestPairingCode?: () => Promise<WallPairingCodeResult>;
  /** Optional pairing-poll provider (defaults to POST /wall/pairing/poll on hub). */
  readonly pollPairingStatus?: (sessionId: string, pollToken: string) => Promise<WallPairingPollResult>;
  /** Optional PairWall RPC adapter (defaults to `AuthService.PairWall` via Connect). */
  readonly pairWall?: (
    input: PairWallSubmitInput & { readonly pairingCode: string }
  ) => Promise<{ readonly wall?: WallDevice; readonly wallToken: string }>;
  /** Optional `WallService.GetSnapshot` adapter (defaults to Connect `WallService`). */
  readonly fetchSnapshot?: (wallToken: string) => Promise<WallSnapshot | null>;
  /** Optional WebSocket factory for deterministic StreamClient tests. */
  readonly webSocketFactory?: WebSocketFactory;
  /** Optional StreamClient factory override. */
  readonly createStreamClient?: (opts: StreamClientOptions) => StreamClient;
  /** Optional fetch implementation for RPC calls. */
  readonly fetch?: typeof globalThis.fetch;
  /** Injectable wall clock returning Unix ms. */
  readonly now?: () => number;
  /** Injectable local Date factory for deterministic ambient_start & nightly reload tests. */
  readonly nowDate?: () => Date;
  /** Injectable timer functions for deterministic Vitest tests. */
  readonly setTimeoutFn?: (fn: () => void, ms: number) => ReturnType<typeof setTimeout>;
  readonly clearTimeoutFn?: (id: ReturnType<typeof setTimeout>) => void;
  readonly setIntervalFn?: (fn: () => void, ms: number) => ReturnType<typeof setInterval>;
  readonly clearIntervalFn?: (id: ReturnType<typeof setInterval>) => void;
  /** Injectable reload callback triggered at 04:00 local time. */
  readonly onNightlyReload?: () => void;
  /** Optional CSPRNG bytes provider for deterministic pairing code tests. */
  readonly randomBytes?: (len: number) => Uint8Array;
}

function modeFromString(raw?: string): WallEffectiveMode {
  const s = (raw || '').trim().toLowerCase();
  if (s === 'summary' || s === 'wall_mode_summary') return 'summary';
  if (s === 'ambient' || s === 'wall_mode_ambient') return 'ambient';
  return 'full';
}

/** Generate an unambiguous 6-character pairing code matching backend's 32-char Crockford alphabet. */
export function generatePairingCode(
  randomBytesFn?: (len: number) => Uint8Array
): string {
  const bytes = new Uint8Array(WALL_PAIRING_CODE_LENGTH);
  if (randomBytesFn) {
    bytes.set(randomBytesFn(WALL_PAIRING_CODE_LENGTH).subarray(0, WALL_PAIRING_CODE_LENGTH));
  } else if (typeof globalThis.crypto !== 'undefined' && typeof globalThis.crypto.getRandomValues === 'function') {
    globalThis.crypto.getRandomValues(bytes);
  } else {
    for (let i = 0; i < bytes.length; i++) {
      bytes[i] = Math.floor(Math.random() * 256);
    }
  }
  let out = '';
  for (let i = 0; i < WALL_PAIRING_CODE_LENGTH; i++) {
    out += WALL_PAIRING_ALPHABET[bytes[i] % WALL_PAIRING_ALPHABET.length];
  }
  return out;
}

/** Resolve the public web wall URL (`/wall/`) for guidance & kiosk instructions. */
export function resolveWebWallUrl(hubOrigin?: string): string {
  if (hubOrigin && hubOrigin.trim() !== '') {
    const clean = hubOrigin.trim().replace(/\/+$/, '');
    return clean.endsWith('/wall') ? `${clean}/` : `${clean}/wall/`;
  }
  if (typeof globalThis.location !== 'undefined' && globalThis.location.origin && globalThis.location.origin !== 'null') {
    return `${globalThis.location.origin.replace(/\/+$/, '')}/wall/`;
  }
  return 'https://guildhall.local/wall/';
}

function readCookieValue(name: string): string | null {
  if (typeof document === 'undefined' || !document.cookie) return null;
  const parts = document.cookie.split(';');
  for (const part of parts) {
    const [rawKey, ...rest] = part.split('=');
    if (rawKey?.trim() === name) {
      try {
        return decodeURIComponent(rest.join('=').trim());
      } catch {
        return rest.join('=').trim();
      }
    }
  }
  return null;
}

function writeCookieValue(name: string, value: string, maxAgeSec: number): void {
  if (typeof document === 'undefined') return;
  try {
    const secure =
      typeof globalThis.location !== 'undefined' && globalThis.location.protocol === 'https:'
        ? '; Secure'
        : '';
    document.cookie = `${name}=${encodeURIComponent(value)}; Path=/; SameSite=Strict; Max-Age=${maxAgeSec}${secure}`;
  } catch {
    // Ignore restricted cookie environments.
  }
}

/** Browser storage adapter persisting wall token in cookie/localStorage and cached snapshot in localStorage. */
export function createBrowserWallStorage(): WallStorageAdapter {
  return {
    loadCredential(): WallCredential | null {
      let parsed: WallCredential | null = null;
      if (typeof localStorage !== 'undefined') {
        try {
          const raw = localStorage.getItem(WALL_CREDENTIAL_STORAGE_KEY);
          if (raw) {
            const obj = JSON.parse(raw) as Partial<WallCredential>;
            if (obj && typeof obj.wallId === 'string' && typeof obj.wallToken === 'string' && obj.wallToken) {
              parsed = {
                wallId: obj.wallId,
                wallToken: obj.wallToken,
                name: obj.name || 'Team room TV',
                scope: obj.scope || 'all',
                mode: obj.mode || 'full',
                ambientStart: obj.ambientStart === undefined ? WALL_DEFAULT_AMBIENT_START : obj.ambientStart,
                language: normalizeLocale(obj.language)
              };
            }
          }
        } catch {
          // Ignore malformed storage entries.
        }
      }
      if (parsed) return parsed;
      const cookieToken = readCookieValue(WALL_COOKIE_NAME);
      if (cookieToken) {
        return {
          wallId: 'wall_cookie',
          wallToken: cookieToken,
          name: 'Team room TV',
          scope: 'all',
          mode: 'full',
          ambientStart: WALL_DEFAULT_AMBIENT_START,
          language: 'en'
        };
      }
      return null;
    },
    saveCredential(cred: WallCredential): void {
      writeCookieValue(WALL_COOKIE_NAME, cred.wallToken, 60 * 60 * 24 * 365);
      if (typeof localStorage !== 'undefined') {
        try {
          localStorage.setItem(WALL_CREDENTIAL_STORAGE_KEY, JSON.stringify(cred));
        } catch {
          // Ignore quota errors.
        }
      }
    },
    clearCredential(): void {
      writeCookieValue(WALL_COOKIE_NAME, '', 0);
      if (typeof localStorage !== 'undefined') {
        try {
          localStorage.removeItem(WALL_CREDENTIAL_STORAGE_KEY);
        } catch {
          // Ignore storage errors.
        }
      }
    },
    loadSnapshot(): WallState | null {
      if (typeof localStorage === 'undefined') return null;
      try {
        const raw = localStorage.getItem(WALL_SNAPSHOT_CACHE_KEY);
        if (!raw) return null;
        const obj = JSON.parse(raw) as WallState;
        if (obj && obj.topic === 'wall' && obj.has_snapshot) {
          return obj;
        }
      } catch {
        // Ignore malformed cache entries.
      }
      return null;
    },
    saveSnapshot(state: WallState): void {
      if (typeof localStorage === 'undefined') return;
      try {
        localStorage.setItem(WALL_SNAPSHOT_CACHE_KEY, JSON.stringify(state));
      } catch {
        // Ignore quota errors.
      }
    },
    clearSnapshot(): void {
      if (typeof localStorage === 'undefined') return;
      try {
        localStorage.removeItem(WALL_SNAPSHOT_CACHE_KEY);
      } catch {
        // Ignore storage errors.
      }
    }
  };
}

/** In-memory storage adapter for deterministic unit tests and private/ephemeral previews. */
export function createMemoryWallStorage(initialCred: WallCredential | null = null): WallStorageAdapter {
  let cred: WallCredential | null = initialCred;
  let snap: WallState | null = null;
  return {
    loadCredential: () => cred,
    saveCredential: (c) => {
      cred = c;
    },
    clearCredential: () => {
      cred = null;
    },
    loadSnapshot: () => snap,
    saveSnapshot: (s) => {
      snap = s;
    },
    clearSnapshot: () => {
      snap = null;
    }
  };
}

function modeFromProtoEnum(mode: WallMode | undefined): WallEffectiveMode {
  if (mode === WallMode.SUMMARY) return 'summary';
  if (mode === WallMode.AMBIENT) return 'ambient';
  return 'full';
}

function isWallOnHubPayload(err: unknown): { matched: boolean; wallUrl?: string } {
  if (err && typeof err === 'object') {
    const rec = err as Record<string, unknown>;
    if (rec.reason === WIRE_REASON_WALL_ON_HUB) {
      const params = (rec.params ?? {}) as Record<string, string>;
      const url =
        (typeof rec.wall_url === 'string' && rec.wall_url) ||
        (typeof rec.wallUrl === 'string' && rec.wallUrl) ||
        params.wallUrl ||
        params.wall_url ||
        (typeof rec.link === 'string' ? rec.link : '');
      return { matched: true, wallUrl: url || undefined };
    }
  }
  const ge = parseGuildError(err);
  if (ge.reason === WIRE_REASON_WALL_ON_HUB) {
    const url = ge.params.wallUrl || ge.params.wall_url || ge.link || undefined;
    return { matched: true, wallUrl: url };
  }
  return { matched: false };
}

export class WallController implements Readable<WallControllerSnapshot> {
  readonly store: WallStore;
  private readonly opts: WallControllerOptions;
  private readonly storage: WallStorageAdapter;
  private readonly appVersion: string;
  private readonly hubWallUrl: string;
  private readonly now: () => number;
  private readonly nowDate: () => Date;
  private readonly setTimeoutFn: (fn: () => void, ms: number) => ReturnType<typeof setTimeout>;
  private readonly clearTimeoutFn: (id: ReturnType<typeof setTimeout>) => void;
  private readonly setIntervalFn: (fn: () => void, ms: number) => ReturnType<typeof setInterval>;
  private readonly clearIntervalFn: (id: ReturnType<typeof setInterval>) => void;

  private readonly pulses = new RingBuffer<WallPulseEvent>(WALL_MAX_PULSES);
  private readonly inner: ReturnType<typeof writable<WallControllerSnapshot>>;

  private stream: StreamClient | null = null;
  private unsubWallTopic: (() => void) | null = null;
  private unsubWallStore: (() => void) | null = null;
  private nightlyReloadHandle: NightlyReloadHandle | null = null;
  private ambientTimerId: ReturnType<typeof setInterval> | null = null;
  private pairingRefreshTimerId: ReturnType<typeof setTimeout> | null = null;
  private pairingPollTimerId: ReturnType<typeof setTimeout> | null = null;
  private activePairingSession: { readonly sessionId: string; readonly pollToken: string; readonly intervalMs: number } | null = null;
  private rpcClient: GuildClient | null = null;
  private disposed = false;

  constructor(options: WallControllerOptions = {}) {
    this.opts = options;
    this.store = options.wallStore ?? createWallStore();
    this.storage = options.storage ?? createBrowserWallStorage();
    this.appVersion = options.appVersion ?? '0.1.0-web-wall';
    this.hubWallUrl = options.wallUrl ?? resolveWebWallUrl(options.hubOrigin);
    this.now = options.now ?? (() => Date.now());
    this.nowDate = options.nowDate ?? (() => new Date(this.now()));
    this.setTimeoutFn = options.setTimeoutFn ?? ((fn, ms) => globalThis.setTimeout(fn, ms));
    this.clearTimeoutFn = options.clearTimeoutFn ?? ((id) => globalThis.clearTimeout(id));
    this.setIntervalFn = options.setIntervalFn ?? ((fn, ms) => globalThis.setInterval(fn, ms));
    this.clearIntervalFn = options.clearIntervalFn ?? ((id) => globalThis.clearInterval(id));

    const initialLocale = normalizeLocale(options.initialLocale ?? 'en');
    const initialWallState = this.store.current();

    this.inner = writable<WallControllerSnapshot>({
      phase: 'unpaired',
      effectiveMode: 'full',
      configuredMode: 'full',
      credential: null,
      pairingCode: '',
      pairingExpiresAt: null,
      pairingError: '',
      revokedNotice: false,
      hubGuidance: null,
      hubWallUrl: this.hubWallUrl,
      locale: initialLocale,
      nightlyReloadAtMs: null,
      wallState: initialWallState,
      pulses: []
    });

    this.unsubWallStore = this.store.subscribe((ws) => {
      const prev = get(this.inner);
      const locale = ws.language ? normalizeLocale(ws.language) : prev.locale;
      const cred = prev.credential;
      const ambientStart = cred ? cred.ambientStart : WALL_DEFAULT_AMBIENT_START;
      const effectiveMode = resolveEffectiveWallMode(
        ws.mode || prev.configuredMode,
        this.nowDate(),
        ambientStart,
        WALL_NIGHTLY_RELOAD_TIME
      );
      const configuredMode = ws.mode ? (ws.mode === 'WALL_MODE_SUMMARY' ? 'summary' : ws.mode === 'WALL_MODE_AMBIENT' ? 'ambient' : 'full') : prev.configuredMode;

      // Persist latest snapshot for fast restart ONLY while actively paired (C33).
      if (cred && ws.has_snapshot && prev.phase !== 'revoked' && prev.phase !== 'unpaired') {
        this.storage.saveSnapshot(ws);
      }

      // Detect newly added shared threads to emit bounded pulse rings.
      if (ws.has_snapshot && prev.wallState.has_snapshot) {
        const oldIds = new Set(prev.wallState.threads.map((t) => t.thread_id));
        for (const t of ws.threads) {
          if (!oldIds.has(t.thread_id)) {
            this.pulses.push({
              id: `pulse_${t.thread_id}_${this.now()}`,
              thread_id: t.thread_id,
              kind: 'thread_started',
              at: this.now()
            });
          }
        }
      }

      this.patch({
        wallState: ws,
        effectiveMode,
        configuredMode,
        locale,
        pulses: this.pulses.toArray()
      });
    });
  }

  subscribe(run: (value: WallControllerSnapshot) => void): () => void {
    return this.inner.subscribe(run);
  }

  current(): WallControllerSnapshot {
    return get(this.inner);
  }

  setLocale(locale: Locale | string): void {
    const normalized = normalizeLocale(locale);
    const cur = this.current();
    const updatedGuidance = cur.hubGuidance
      ? {
          ...formatWallOnHubGuidance(
            normalized,
            cur.hubGuidance.wallUrl,
            cur.hubGuidance.key === 'wall.pair.onHub' ? 'wall.pair.onHub' : 'wall.onHub.guidance'
          ),
          wallUrl: cur.hubGuidance.wallUrl
        }
      : null;
    this.patch({ locale: normalized, hubGuidance: updatedGuidance });
  }

  /**
   * Boot the web wall controller:
   * - Schedules nightly `04:00` local clean reload.
   * - Starts the ambient clock check timer.
   * - If paired credential exists, restores cached snapshot for instant `< 2 s` first frame and
   *   connects to the live `wall` topic stream.
   * - Otherwise enters unpaired mode and generates/requests a 6-character pairing code.
   */
  async start(): Promise<void> {
    if (this.disposed) return;

    this.armNightlyReload();
    this.startAmbientClockWatcher();

    const savedCred = this.storage.loadCredential();
    if (savedCred && savedCred.wallToken) {
      const cachedSnap = this.storage.loadSnapshot();
      if (cachedSnap) {
        this.store.restoreCachedState(cachedSnap);
      }
      this.connectWithCredential(savedCred);
      return;
    }

    await this.enterPairingScreen({ revokedNotice: false });
  }

  /** Re-evaluate effective mode against current clock (e.g. crossing `ambient_start` 19:00 -> 04:00). */
  evaluateAmbientClock(atDate?: Date): WallEffectiveMode {
    const cur = this.current();
    const ambientStart = cur.credential ? cur.credential.ambientStart : WALL_DEFAULT_AMBIENT_START;
    const nextMode = resolveEffectiveWallMode(
      cur.wallState.mode || cur.configuredMode,
      atDate ?? this.nowDate(),
      ambientStart,
      WALL_NIGHTLY_RELOAD_TIME
    );
    if (nextMode !== cur.effectiveMode) {
      this.patch({ effectiveMode: nextMode });
    }
    return nextMode;
  }

  /**
   * Enter unpaired pairing screen and request a hub-registered 6-character pairing code via
   * `POST /wall/pairing/start`. NEVER fabricates a local code when offline or unreachable.
   * If the hub responds with `wall_on_hub` (8 GB baseline hub opened locally), switches straight
   * to the friendly `hub_blocked` guidance screen without EVER showing the raw code.
   */
  async enterPairingScreen(opts: { readonly revokedNotice?: boolean } = {}): Promise<void> {
    this.stopStream();
    this.clearPairingTimers();

    const cur = this.current();
    this.patch({
      phase: 'unpaired',
      credential: null,
      pairingCode: '',
      pairingExpiresAt: null,
      pairingError: '',
      hubGuidance: null,
      revokedNotice: opts.revokedNotice ?? false
    });

    try {
      const codeResult = this.opts.requestPairingCode
        ? await this.opts.requestPairingCode()
        : await this.requestHubPairingCode();
      if (this.disposed) return;

      const cleanCode = (codeResult.code || '').trim().toUpperCase();
      if (cleanCode.length !== WALL_PAIRING_CODE_LENGTH) {
        throw new Error('Hub returned an invalid pairing code');
      }

      this.patch({
        phase: 'unpaired',
        pairingCode: cleanCode,
        pairingExpiresAt: codeResult.expiresAt,
        pairingError: '',
        hubWallUrl: codeResult.wallUrl || cur.hubWallUrl
      });

      const ttlMs = Math.max(5_000, codeResult.expiresAt - this.now());
      this.pairingRefreshTimerId = this.setTimeoutFn(() => {
        this.pairingRefreshTimerId = null;
        if (!this.disposed && this.current().phase === 'unpaired') {
          void this.enterPairingScreen({ revokedNotice: this.current().revokedNotice });
        }
      }, ttlMs);

      if (codeResult.sessionId && codeResult.pollToken) {
        this.activePairingSession = {
          sessionId: codeResult.sessionId,
          pollToken: codeResult.pollToken,
          intervalMs: Math.max(250, codeResult.pollIntervalMs ?? 1500)
        };
        this.scheduleNextPairingPoll();
      }
    } catch (err) {
      if (this.disposed) return;
      const onHub = isWallOnHubPayload(err);
      if (onHub.matched) {
        this.showWallOnHubGuidance(onHub.wallUrl || this.hubWallUrl, 'wall.pair.onHub');
        return;
      }
      const ge = parseGuildError(err);
      this.patch({
        phase: 'unpaired',
        pairingCode: '',
        pairingExpiresAt: null,
        pairingError: ge.message
      });
      this.pairingRefreshTimerId = this.setTimeoutFn(() => {
        this.pairingRefreshTimerId = null;
        if (!this.disposed && this.current().phase === 'unpaired') {
          void this.enterPairingScreen({ revokedNotice: this.current().revokedNotice });
        }
      }, 5_000);
    }
  }

  /** Execute one pairing status poll cycle immediately (exposed for deterministic tests & retry). */
  async pollPairingOnce(): Promise<boolean> {
    const sess = this.activePairingSession;
    if (this.disposed || !sess || this.current().phase !== 'unpaired') {
      return false;
    }
    try {
      const res = this.opts.pollPairingStatus
        ? await this.opts.pollPairingStatus(sess.sessionId, sess.pollToken)
        : await this.pollHubPairingStatus(sess.sessionId, sess.pollToken);
      if (this.disposed || this.activePairingSession?.sessionId !== sess.sessionId) {
        return false;
      }
      if (res.status === 'paired' && res.wallToken) {
        this.clearPairingTimers();
        const cur = this.current();
        const cred: WallCredential = {
          wallId: res.wall?.id || `wall_${cur.pairingCode.toLowerCase()}`,
          wallToken: res.wallToken,
          name: res.wall?.name || 'Team room TV',
          scope: res.wall?.scope || 'all',
          mode: modeFromString(res.wall?.mode),
          ambientStart:
            res.wall?.ambient_start !== undefined ? res.wall.ambient_start : WALL_DEFAULT_AMBIENT_START,
          language: normalizeLocale(res.wall?.language ?? cur.locale)
        };
        this.storage.saveCredential(cred);
        this.connectWithCredential(cred);
        return true;
      }
      if (res.status === 'expired') {
        void this.enterPairingScreen({ revokedNotice: this.current().revokedNotice });
        return false;
      }
    } catch {
      // Transient poll error: keep current hub-registered code until TTL or next poll.
    }
    this.scheduleNextPairingPoll();
    return false;
  }

  private scheduleNextPairingPoll(): void {
    const sess = this.activePairingSession;
    if (this.disposed || !sess || this.current().phase !== 'unpaired') {
      return;
    }
    if (this.pairingPollTimerId !== null) {
      this.clearTimeoutFn(this.pairingPollTimerId);
    }
    this.pairingPollTimerId = this.setTimeoutFn(() => {
      this.pairingPollTimerId = null;
      void this.pollPairingOnce();
    }, sess.intervalMs);
  }

  private resolveHubOrigin(): string {
    if (this.opts.hubOrigin && this.opts.hubOrigin.trim() !== '') {
      return this.opts.hubOrigin.trim().replace(/\/+$/, '');
    }
    if (typeof globalThis.location !== 'undefined' && globalThis.location.origin && globalThis.location.origin !== 'null') {
      return globalThis.location.origin.replace(/\/+$/, '');
    }
    return '';
  }

  private async requestHubPairingCode(): Promise<WallPairingCodeResult> {
    const fetchFn = this.opts.fetch ?? globalThis.fetch;
    if (typeof fetchFn !== 'function') {
      throw new Error('Hub fetch is unavailable');
    }
    const base = this.resolveHubOrigin();
    const resp = await fetchFn(`${base}/wall/pairing/start`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        kind: 'web_wall',
        app_version: this.appVersion
      })
    });
    const text = await resp.text();
    let payload: Record<string, unknown> = {};
    if (text) {
      try {
        payload = JSON.parse(text) as Record<string, unknown>;
      } catch {
        payload = {};
      }
    }
    if (!resp.ok) {
      const reason = typeof payload.reason === 'string' ? payload.reason : '';
      if (reason === WIRE_REASON_WALL_ON_HUB) {
        const err = new Error(typeof payload.message === 'string' ? payload.message : 'wall blocked on 8 GB hub') as Error & {
          reason?: string;
          params?: Record<string, string>;
        };
        err.reason = WIRE_REASON_WALL_ON_HUB;
        err.params = {
          wall_url: typeof payload.wall_url === 'string' ? payload.wall_url : this.hubWallUrl,
          guidance_key: typeof payload.guidance_key === 'string' ? payload.guidance_key : 'wall.pair.onHub'
        };
        throw err;
      }
      throw new Error(
        typeof payload.message === 'string' && payload.message
          ? payload.message
          : `Hub pairing request failed (HTTP ${resp.status})`
      );
    }
    return {
      code: typeof payload.code === 'string' ? payload.code : '',
      expiresAt: typeof payload.expires_at === 'number' ? payload.expires_at : this.now() + WALL_PAIRING_CODE_TTL_MS,
      wallUrl: typeof payload.wall_url === 'string' && payload.wall_url ? payload.wall_url : this.hubWallUrl,
      sessionId: typeof payload.session_id === 'string' ? payload.session_id : undefined,
      pollToken: typeof payload.poll_token === 'string' ? payload.poll_token : undefined,
      pollIntervalMs: typeof payload.poll_interval_ms === 'number' ? payload.poll_interval_ms : 1500
    };
  }

  private async pollHubPairingStatus(sessionId: string, pollToken: string): Promise<WallPairingPollResult> {
    const fetchFn = this.opts.fetch ?? globalThis.fetch;
    if (typeof fetchFn !== 'function') {
      return { status: 'pending' };
    }
    const base = this.resolveHubOrigin();
    const resp = await fetchFn(`${base}/wall/pairing/poll`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        session_id: sessionId,
        poll_token: pollToken
      })
    });
    if (!resp.ok) {
      return { status: 'pending' };
    }
    const payload = (await resp.json()) as Record<string, unknown>;
    const st = payload.status;
    if (st === 'paired') {
      return {
        status: 'paired',
        wall: payload.wall as WallPairingPollResult['wall'],
        wallToken: typeof payload.wall_token === 'string' ? payload.wall_token : ''
      };
    }
    if (st === 'expired') {
      return { status: 'expired' };
    }
    return {
      status: 'pending',
      code: typeof payload.code === 'string' ? payload.code : undefined,
      expiresAt: typeof payload.expires_at === 'number' ? payload.expires_at : undefined
    };
  }

  /** Display friendly 8 GB hub guidance (`wall.pair.onHub` / `wall.onHub.guidance`), zero raw error code. */
  showWallOnHubGuidance(
    wallUrl?: string,
    variant: 'wall.pair.onHub' | 'wall.onHub.guidance' | 'wall.onHub.body' = 'wall.pair.onHub'
  ): void {
    this.stopStream();
    this.clearPairingTimers();
    const cur = this.current();
    const resolvedUrl = (wallUrl || cur.hubWallUrl || this.hubWallUrl).trim();
    const guidance = formatWallOnHubGuidance(cur.locale, resolvedUrl, variant);
    this.patch({
      phase: 'hub_blocked',
      credential: null,
      pairingError: '',
      hubWallUrl: resolvedUrl,
      hubGuidance: {
        ...guidance,
        wallUrl: resolvedUrl
      }
    });
  }

  /**
   * Complete pairing via `AuthService.PairWall` (defaulting to `WALL_MODE_FULL` per R51 / Q24).
   * Handles `wall_on_hub` cleanly by showing friendly guidance with ZERO raw `wall_on_hub` text.
   */
  async pairWithCode(input: PairWallSubmitInput = {}): Promise<boolean> {
    const cur = this.current();
    const code = (input.pairingCode ?? cur.pairingCode).trim().toUpperCase();
    if (code.length !== WALL_PAIRING_CODE_LENGTH) {
      this.patch({ pairingError: wallCopyOf(cur.locale, 'pairingCodeInvalid') });
      return false;
    }

    const locale = normalizeLocale(input.language ?? cur.locale);
    const mode = input.mode ?? WallMode.FULL;
    const ambientStart = input.ambientStart === undefined ? WALL_DEFAULT_AMBIENT_START : input.ambientStart;

    try {
      let resp: { readonly wall?: WallDevice; readonly wallToken: string };
      if (this.opts.pairWall) {
        resp = await this.opts.pairWall({
          ...input,
          pairingCode: code,
          mode,
          ambientStart,
          language: locale
        });
      } else {
        const client = this.ensureRpcClient();
        const raw = await client.auth.pairWall(
          create(PairWallRequestSchema, {
            idempotencyKey: createIdempotencyKey(this.now()),
            pairingCode: code,
            name: input.name || 'Team room TV',
            scope: input.scope || 'all',
            mode,
            ambientStart: ambientStart ?? undefined,
            language: locale,
            appVersion: this.appVersion
          })
        );
        resp = { wall: raw.wall, wallToken: raw.wallToken };
      }

      if (!resp.wallToken) {
        this.patch({ pairingError: wallCopyOf(locale, 'pairingCodeInvalid') });
        return false;
      }

      const cred: WallCredential = {
        wallId: resp.wall?.id || `wall_${code.toLowerCase()}`,
        wallToken: resp.wallToken,
        name: resp.wall?.name || input.name || 'Team room TV',
        scope: resp.wall?.scope || input.scope || 'all',
        mode: modeFromProtoEnum(resp.wall?.mode ?? mode),
        ambientStart:
          resp.wall?.ambientStart !== undefined ? resp.wall.ambientStart : ambientStart,
        language: locale
      };

      this.storage.saveCredential(cred);
      this.connectWithCredential(cred);
      return true;
    } catch (err) {
      const onHub = isWallOnHubPayload(err);
      if (onHub.matched) {
        this.showWallOnHubGuidance(onHub.wallUrl || this.hubWallUrl, 'wall.pair.onHub');
        return false;
      }
      this.patch({ pairingError: wallCopyOf(cur.locale, 'pairingCodeInvalid') });
      return false;
    }
  }

  /**
   * Immediately handle revocation (`4003` WebSocket close or `wall.revoked` / `device_revoked`):
   * disconnects stream, wipes wall token & cached snapshot (C33), resets WallStore, and
   * returns straight to the pairing screen with a fresh 6-character code.
   */
  handleRevoked(): void {
    this.stopStream();
    this.storage.clearCredential();
    this.storage.clearSnapshot();
    this.store.reset();
    this.pulses.clear();
    void this.enterPairingScreen({ revokedNotice: true });
  }

  /** Connect to live `/stream` topic `wall` using an existing paired wall credential. */
  connectWithCredential(cred: WallCredential): void {
    this.stopStream();
    this.clearPairingTimers();

    const effectiveMode = resolveEffectiveWallMode(
      cred.mode,
      this.nowDate(),
      cred.ambientStart,
      WALL_NIGHTLY_RELOAD_TIME
    );

    this.patch({
      phase: 'connecting',
      credential: cred,
      configuredMode: cred.mode,
      effectiveMode,
      locale: cred.language,
      pairingError: '',
      revokedNotice: false,
      hubGuidance: null
    });

    const streamOpts: StreamClientOptions = {
      url: this.opts.hubOrigin,
      deviceId: cred.wallId,
      appVersion: this.appVersion,
      getLanguage: () => this.current().locale,
      getAccessToken: () => cred.wallToken,
      backoffJitter: 0,
      webSocketFactory: this.opts.webSocketFactory,
      now: this.now,
      onDeviceRevoked: () => {
        this.handleRevoked();
      },
      onStateChange: (st) => {
        if (this.disposed) return;
        const cur = this.current();
        if (!cur.credential) return;
        if (st.status === 'connected') {
          this.patch({ phase: 'connected' });
        } else if (st.status === 'reconnecting') {
          this.patch({ phase: 'reconnecting' });
        } else if (st.status === 'connecting') {
          this.patch({ phase: cur.wallState.has_snapshot ? 'reconnecting' : 'connecting' });
        }
      }
    };

    const client = this.opts.createStreamClient
      ? this.opts.createStreamClient(streamOpts)
      : new StreamClient(streamOpts);
    this.stream = client;
    this.unsubWallTopic = this.store.bindStream(client);
    client.connect();

    // Hydrate initial snapshot via `WallService.GetSnapshot` alongside live `/stream` connection.
    if (
      this.opts.fetchSnapshot ||
      this.opts.fetch ||
      (!this.opts.webSocketFactory && typeof globalThis.fetch === 'function')
    ) {
      void this.hydrateSnapshotOnce(cred.wallToken);
    }
  }

  /** Manually fetch a fresh snapshot via `WallService.GetSnapshot` (used on boot / resync fallback). */
  async hydrateSnapshotOnce(tokenOverride?: string): Promise<boolean> {
    const token = tokenOverride ?? this.current().credential?.wallToken;
    if (!token) return false;

    try {
      let snap: WallSnapshot | null = null;
      if (this.opts.fetchSnapshot) {
        snap = await this.opts.fetchSnapshot(token);
      } else {
        const wallClient = createGuildClient({
          baseUrl: this.opts.hubOrigin,
          fetch: this.opts.fetch,
          getAccessToken: () => token
        });
        const resp = await wallClient
          .service(WallService)
          .getSnapshot(create(WallServiceGetSnapshotRequestSchema, {}));
        snap = resp.snapshot ?? null;
      }
      if (snap && !this.disposed) {
        this.store.applySnapshotProto(snap);
        return true;
      }
      return false;
    } catch (err) {
      if (isDeviceRevoked(err)) {
        this.handleRevoked();
        return false;
      }
      const onHub = isWallOnHubPayload(err);
      if (onHub.matched) {
        this.showWallOnHubGuidance(onHub.wallUrl || this.hubWallUrl, 'wall.onHub.guidance');
      }
      return false;
    }
  }

  /** Stop timers, close WebSocket cleanly, and release all listeners. */
  dispose(): void {
    this.disposed = true;
    this.stopStream();
    this.clearPairingTimers();
    this.nightlyReloadHandle?.cancel();
    this.nightlyReloadHandle = null;
    if (this.ambientTimerId !== null) {
      this.clearIntervalFn(this.ambientTimerId);
      this.ambientTimerId = null;
    }
    this.unsubWallStore?.();
    this.unsubWallStore = null;
  }

  private armNightlyReload(): void {
    this.nightlyReloadHandle?.cancel();
    this.nightlyReloadHandle = scheduleNightlyReload({
      targetHHMM: WALL_NIGHTLY_RELOAD_TIME,
      now: () => this.nowDate(),
      setTimeoutFn: this.setTimeoutFn,
      clearTimeoutFn: this.clearTimeoutFn,
      onReload: this.opts.onNightlyReload
    });
    this.patch({ nightlyReloadAtMs: this.nightlyReloadHandle.scheduledForMs });
  }

  private startAmbientClockWatcher(): void {
    if (this.ambientTimerId !== null) {
      this.clearIntervalFn(this.ambientTimerId);
    }
    this.ambientTimerId = this.setIntervalFn(() => {
      if (!this.disposed) {
        this.evaluateAmbientClock();
      }
    }, 15_000);
  }

  private stopStream(): void {
    this.unsubWallTopic?.();
    this.unsubWallTopic = null;
    if (this.stream) {
      this.stream.disconnect();
      this.stream = null;
    }
  }

  private clearPairingTimers(): void {
    if (this.pairingRefreshTimerId !== null) {
      this.clearTimeoutFn(this.pairingRefreshTimerId);
      this.pairingRefreshTimerId = null;
    }
    if (this.pairingPollTimerId !== null) {
      this.clearTimeoutFn(this.pairingPollTimerId);
      this.pairingPollTimerId = null;
    }
    this.activePairingSession = null;
  }

  private ensureRpcClient(): GuildClient {
    if (!this.rpcClient) {
      this.rpcClient = createGuildClient({
        baseUrl: this.opts.hubOrigin,
        fetch: this.opts.fetch
      });
    }
    return this.rpcClient;
  }

  private patch(update: Partial<WallControllerSnapshot>): void {
    this.inner.update((prev) => ({ ...prev, ...update }));
  }
}
