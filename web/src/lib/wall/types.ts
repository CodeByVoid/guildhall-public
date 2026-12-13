// Core domain types, bounded ring buffer, mode/ambient resolution, D2 defense-in-depth
// private-thread filtering, and dynamic build-queue window formatting for WP-311 Web Wall
// (Dev Plan §12.1–§12.13, §16.10–§16.11, Master Plan C33, R1, R22, R51, D2).

import { formatClockTime, formatCountdown, normalizeLocale, translate, type Locale } from '$lib/l10n';
import type {
  WallLineState,
  WallProjectState,
  WallQueueState,
  WallState,
  WallThreadState
} from '$lib/state/reducers';

export type WallEffectiveMode = 'full' | 'summary' | 'ambient';

export type WallWaitingKind =
  | 'none'
  | 'person'
  | 'red_line'
  | 'build'
  | 'slot'
  | 'lock'
  | 'heavy_window';

export type WallPulseKind = 'tests_passed' | 'tests_failed' | 'pr_merged' | 'thread_started';

export type WallConnectionPhase =
  | 'unpaired'
  | 'hub_blocked'
  | 'connecting'
  | 'connected'
  | 'reconnecting'
  | 'revoked';

/** Bounded capacity limits enforcing flat <= 300 MB memory over 8+ hours (Dev Plan §12.8). */
export const WALL_MAX_PROJECTS = 8;
export const WALL_MAX_THREADS = 40;
export const WALL_MAX_RECENT_PER_THREAD = 3;
export const WALL_MAX_RECENT_CHARS = 280;
export const WALL_MAX_CODE_LINES = 12;
export const WALL_MAX_CODE_CHARS = 600;
export const WALL_MAX_LOG_TAIL_LINES = 8;
export const WALL_MAX_NEXT_QUEUED = 2;
export const WALL_MAX_PULSES = 32;
export const WALL_MAX_TICKER_ITEMS = 16;
export const WALL_MAX_FRAME_SAMPLES = 60;
export const WALL_MAX_DPR = 1.5;
export const WALL_DEFAULT_AMBIENT_START = '19:00';
export const WALL_NIGHTLY_RELOAD_TIME = '04:00';
export const WALL_PAIRING_CODE_LENGTH = 6;
export const WALL_PAIRING_CODE_TTL_MS = 10 * 60 * 1000;
export const WALL_PAIRING_ALPHABET = '23456789ABCDEFGHJKLMNPQRSTUVWXYZ';

/** Six canonical project lifecycle stages shown on project stage bars (Master Plan C33). */
export const WALL_PROJECT_STAGES = [
  'requirements',
  'design',
  'development',
  'testing',
  'release',
  'retrospective'
] as const;

export type WallProjectStage = (typeof WALL_PROJECT_STAGES)[number];

/**
 * Extended thread shape accepted by layout & renderer.
 * Includes optional `visibility` strictly for D2 defense-in-depth filtering so even if a caller
 * passes a thread carrying `visibility: 'private'`, it can never be rendered in any mode.
 */
export interface WallThreadRenderInput extends WallThreadState {
  readonly visibility?: 'shared' | 'private' | string;
  readonly is_private?: boolean;
  readonly step_index?: number;
  readonly step_total?: number;
  readonly step_label?: string;
  readonly waiting_kind?: WallWaitingKind;
  readonly backend_kind?: string;
  readonly red_line_deadline_at?: number | null;
}

/** Queued build job summary shown in the build queue footer (running + next 2). */
export interface WallQueuedJobSummary {
  readonly job_id: string;
  readonly kind?: string;
  readonly project_id?: string;
  readonly title?: string;
  readonly route_label: string;
  readonly position: number;
  readonly eta_at?: number | null;
  readonly visibility?: 'shared' | 'private' | string;
}

/** Optional supplemental build queue metadata extending the core `WallQueueState`. */
export interface WallQueueRenderInput extends WallQueueState {
  readonly next_queued?: readonly WallQueuedJobSummary[];
  readonly waiting_count?: number;
  readonly next_window_end_at?: number | null;
  readonly heavy_waiting?: boolean;
}

/** Calm day summary displayed in `ambient` mode (shared projects & threads only). */
export interface WallDaySummary {
  readonly date: string;
  readonly active_projects: number;
  readonly shared_threads_live: number;
  readonly running_turns: number;
  readonly builds_queued: number;
  readonly builds_succeeded?: number;
  readonly prs_merged?: number;
}

/** Upcoming item displayed in tomorrow's schedule during `ambient` mode. */
export interface WallScheduleEntry {
  readonly kind: string;
  readonly label: string;
  readonly scheduled_at: string;
  readonly date?: string;
}

export interface WallAmbientData {
  readonly day_summary: WallDaySummary;
  readonly tomorrow_schedule: readonly WallScheduleEntry[];
}

export interface WallPulseEvent {
  readonly id: string;
  readonly thread_id: string;
  readonly kind: WallPulseKind;
  readonly at: number;
}

export interface WallTickerItem {
  readonly id: string;
  readonly text: string;
  readonly at: number;
  readonly kind?: WallPulseKind | 'info';
}

/** Complete input consumed by `WallCanvasRenderer.render()`. */
export interface WallRenderState {
  readonly state: WallState;
  /** Optional rich thread metadata (or raw threads for defense-in-depth D2 checks). */
  readonly threadsOverride?: readonly WallThreadRenderInput[];
  /** Optional private thread IDs explicitly excluded by D2 defense-in-depth. */
  readonly privateThreadIds?: ReadonlySet<string>;
  /** Optional extended queue metadata (next 2 queued jobs with routes, window end timestamp). */
  readonly queueOverride?: WallQueueRenderInput | null;
  /** Configured device ambient start HH:MM (default `19:00`, or `null` for never). */
  readonly ambientStart?: string | null;
  /** Configured ambient end HH:MM (default `04:00` nightly reload). */
  readonly ambientEnd?: string;
  /** Optional explicit ambient summary & tomorrow schedule. */
  readonly ambientData?: WallAmbientData | null;
  /** Connection overlay state (`reconnecting` draws overlay over frozen map). */
  readonly connectionPhase?: WallConnectionPhase;
  /** Active pulses ring buffer snapshot. */
  readonly pulses?: readonly WallPulseEvent[];
  /** Recent ticker lines (shown in full mode only). */
  readonly ticker?: readonly WallTickerItem[];
  /** Current wall-clock timestamp in ms (injectable for deterministic tests). */
  readonly nowMs: number;
  /** Elapsed animation ms for deterministic comet/orbit motion. */
  readonly elapsedMs?: number;
  /** Locale (`en` or `zh-Hans` only). */
  readonly locale?: Locale | string;
  /** Optional 24-hour clock flag for English times (zh-Hans is always 24h). */
  readonly clock24h?: boolean;
  /** Optional active spotlight index override for deterministic Full LivePanel testing. */
  readonly spotlightIndex?: number;
  /** Optional local timezone offset/formatter helper for ambient hour checks. */
  readonly localNowDate?: Date;
}

/**
 * Fixed-capacity ring buffer with O(1) push and zero unbounded growth over long kiosk runs
 * (Dev Plan §12.8 8-hour soak memory target <= 300 MB).
 */
export class RingBuffer<T> {
  private readonly capacity: number;
  private readonly slots: Array<T | undefined>;
  private head = 0;
  private count = 0;

  constructor(capacity: number) {
    if (!Number.isInteger(capacity) || capacity <= 0) {
      throw new Error(`RingBuffer capacity must be a positive integer, got ${capacity}`);
    }
    this.capacity = capacity;
    this.slots = new Array<T | undefined>(capacity);
  }

  get maxCapacity(): number {
    return this.capacity;
  }

  get length(): number {
    return this.count;
  }

  push(item: T): void {
    const idx = (this.head + this.count) % this.capacity;
    if (this.count < this.capacity) {
      this.slots[idx] = item;
      this.count += 1;
    } else {
      this.slots[this.head] = item;
      this.head = (this.head + 1) % this.capacity;
    }
  }

  clear(): void {
    this.slots.fill(undefined);
    this.head = 0;
    this.count = 0;
  }

  toArray(): T[] {
    const out: T[] = new Array<T>(this.count);
    for (let i = 0; i < this.count; i++) {
      out[i] = this.slots[(this.head + i) % this.capacity] as T;
    }
    return out;
  }

  /** Iterate oldest -> newest without allocating an intermediate array. */
  forEach(fn: (item: T, index: number) => void): void {
    for (let i = 0; i < this.count; i++) {
      fn(this.slots[(this.head + i) % this.capacity] as T, i);
    }
  }
}

/** Normalize any protobuf enum name or lowercase mode string to a `WallEffectiveMode` (R51: default `full`). */
export function normalizeWallMode(raw: string | null | undefined): WallEffectiveMode {
  const s = (raw ?? '').trim().toUpperCase();
  if (s === 'WALL_MODE_SUMMARY' || s === 'SUMMARY') return 'summary';
  if (s === 'WALL_MODE_AMBIENT' || s === 'AMBIENT') return 'ambient';
  return 'full';
}

/** Parse `HH:MM` (00:00..23:59) into minutes since midnight; returns null when invalid. */
export function parseHHMM(raw: string | null | undefined): number | null {
  if (!raw) return null;
  const trimmed = raw.trim();
  const parts = trimmed.split(':');
  if (parts.length !== 2 || parts[0].length < 1 || parts[0].length > 2 || parts[1].length !== 2) {
    return null;
  }
  const h = Number(parts[0]);
  const m = Number(parts[1]);
  if (!Number.isInteger(h) || !Number.isInteger(m) || h < 0 || h > 23 || m < 0 || m > 59) {
    return null;
  }
  return h * 60 + m;
}

/** Reports whether `nowDate` (hub local time) falls inside `[ambientStart, ambientEnd)` (midnight wrap supported). */
export function isInAmbientWindow(
  nowDate: Date,
  ambientStart: string | null | undefined = WALL_DEFAULT_AMBIENT_START,
  ambientEnd: string = WALL_NIGHTLY_RELOAD_TIME
): boolean {
  if (ambientStart === null || ambientStart === undefined || ambientStart.trim() === '') {
    return false;
  }
  const startMin = parseHHMM(ambientStart);
  const endMin = parseHHMM(ambientEnd);
  if (startMin === null || endMin === null || startMin === endMin) {
    return false;
  }
  const nowMin = nowDate.getHours() * 60 + nowDate.getMinutes();
  if (startMin < endMin) {
    return nowMin >= startMin && nowMin < endMin;
  }
  // Crosses midnight (e.g. 19:00 -> 04:00).
  return nowMin >= startMin || nowMin < endMin;
}

/**
 * Resolve effective display mode for the wall device at `nowDate`:
 * - Configured `ambient` stays ambient all day.
 * - Configured `full` or `summary` automatically switches to `ambient` during `[ambientStart, ambientEnd)`
 *   (default `19:00` -> `04:00` hub local time) unless `ambientStart` is explicitly `null`/empty.
 */
export function resolveEffectiveWallMode(
  configuredModeRaw: string | null | undefined,
  nowDate: Date,
  ambientStart: string | null | undefined = WALL_DEFAULT_AMBIENT_START,
  ambientEnd: string = WALL_NIGHTLY_RELOAD_TIME
): WallEffectiveMode {
  const configured = normalizeWallMode(configuredModeRaw);
  if (configured === 'ambient') {
    return 'ambient';
  }
  if (isInAmbientWindow(nowDate, ambientStart, ambientEnd)) {
    return 'ambient';
  }
  return configured;
}

/**
 * D2 Defense-in-Depth Privacy Barrier + Mode Projection:
 * - Strictly excludes any thread marked `visibility === 'private'` or `is_private === true`
 *   or present in `privateThreadIds` across ALL modes (`full`, `summary`, `ambient`).
 * - Strips thread `title` and `recent[]` in `summary` and `ambient` modes so ZERO message text
 *   can ever reach layout or canvas drawing when mode is not `full`.
 */
export function filterAndProjectWallThreads(
  threads: readonly WallThreadRenderInput[],
  effectiveMode: WallEffectiveMode,
  privateThreadIds?: ReadonlySet<string>
): WallThreadRenderInput[] {
  const out: WallThreadRenderInput[] = [];
  const isFull = effectiveMode === 'full';
  for (let i = 0; i < threads.length && out.length < WALL_MAX_THREADS; i++) {
    const t = threads[i];
    if (!t) continue;
    if (t.is_private === true) continue;
    if (typeof t.visibility === 'string' && t.visibility.trim().toLowerCase() === 'private') {
      continue;
    }
    if (privateThreadIds && privateThreadIds.has(t.thread_id)) {
      continue;
    }
    out.push({
      ...t,
      title: isFull ? t.title : '',
      recent: isFull ? t.recent.slice(-WALL_MAX_RECENT_PER_THREAD) : []
    });
  }
  return out;
}

/** Truncate text cleanly with an ellipsis without exceeding `maxChars`. */
export function truncateWallText(raw: string, maxChars: number): string {
  const clean = raw.trim();
  if (maxChars <= 0 || clean.length <= maxChars) return clean;
  if (maxChars === 1) return '…';
  return `${clean.slice(0, maxChars - 1).trimEnd()}…`;
}

/** Detect whether a `WallLineState` carries a code snippet (fenced block or code-like lines). */
export function isCodeWallLine(line: WallLineState): boolean {
  return line.text.includes('```') || line.text.includes('\n');
}

/** Extract clean display lines from a code snippet line (bounded to <= 12 lines). */
export function extractCodeSnippetLines(raw: string, maxLines = WALL_MAX_CODE_LINES): string[] {
  const normalized = raw.replaceAll('\r\n', '\n').trim();
  const stripped = normalized
    .replace(/^```[a-zA-Z0-9_+-]*\n?/, '')
    .replace(/\n?```$/, '');
  const lines = stripped.split('\n');
  if (lines.length <= maxLines) return lines;
  return [...lines.slice(0, maxLines - 1), '…'];
}

/**
 * Normalize a build queue route label for footer badges:
 * preserves `hub`, `node:<name>`, `node: <name>`, `cloud: <runner name>`, and `window`.
 */
export function formatWallRouteLabel(raw: string | null | undefined, locale: Locale = 'en'): string {
  const trimmed = (raw ?? '').trim();
  if (!trimmed) {
    return locale === 'zh-Hans' ? '中枢' : 'hub';
  }
  const lower = trimmed.toLowerCase();
  if (lower === 'hub') {
    return 'hub';
  }
  if (lower.startsWith('cloud:')) {
    const runner = trimmed.slice('cloud:'.length).trim();
    return runner ? `cloud: ${runner}` : 'cloud';
  }
  if (lower.startsWith('node:')) {
    const name = trimmed.slice('node:'.length).trim();
    return name ? `node: ${name}` : 'node';
  }
  return trimmed;
}

/**
 * Format the dynamic exclusive heavy-job window footer string from configured `{start}`/`{end}`.
 * Strictly reads from live queue fields and `$lib/l10n` templates — ZERO hardcoded clock times.
 */
export function formatWallWindowLine(
  queue: WallQueueRenderInput | null | undefined,
  localeInput: Locale | string,
  nowMs: number,
  clock24h = true
): string {
  if (!queue) return '';
  const locale = normalizeLocale(localeInput);

  if (queue.run_now_by_name && queue.run_now_by_name.trim() !== '') {
    const timeStr = queue.run_now_at
      ? formatClockTime(queue.run_now_at, locale, clock24h)
      : formatClockTime(nowMs, locale, clock24h);
    return translate(locale, 'wall.footer.runNow', {
      name: queue.run_now_by_name.trim(),
      time: timeStr
    });
  }

  const start = (queue.heavy_window_start ?? '').trim();
  const end = (queue.heavy_window_end ?? '').trim();

  if (queue.heavy_window_active && end) {
    const remMs =
      queue.next_window_end_at && queue.next_window_end_at > nowMs
        ? queue.next_window_end_at - nowMs
        : 60_000;
    const countdown = formatCountdown(remMs, locale);
    return translate(locale, 'wall.footer.windowActive', { end, countdown });
  }

  if (queue.heavy_waiting && start) {
    return translate(locale, 'wall.footer.heavyWaiting', { start });
  }

  if (start && end) {
    return translate(locale, 'wall.footer.window', { start, end });
  }

  return '';
}

/** Map a project's stage string to its 0..5 index in the 6-part stage bar. */
export function resolveProjectStageIndex(stageRaw: string): number {
  const s = (stageRaw ?? '').trim().toLowerCase();
  if (!s) return 0;
  if (s.includes('retro') || s.includes('done') || s.includes('phase-4') || s.includes('archive')) {
    return 5;
  }
  if (s.includes('release') || s.includes('ship') || s.includes('phase-3')) return 4;
  if (s.includes('test') || s.includes('qa') || s.includes('verify') || s.includes('phase-2')) {
    return 3;
  }
  if (s.includes('dev') || s.includes('build') || s.includes('impl') || s.includes('phase-1')) {
    return 2;
  }
  if (s.includes('design') || s.includes('arch') || s.includes('spec')) return 1;
  return 0;
}

/** Build calm default `WallAmbientData` directly from a `WallState` when server detail isn't attached. */
export function deriveAmbientData(
  state: WallState,
  queue: WallQueueRenderInput | null,
  nowDate: Date,
  localeInput: Locale | string
): WallAmbientData {
  const locale = normalizeLocale(localeInput);
  const yyyy = nowDate.getFullYear();
  const mm = String(nowDate.getMonth() + 1).padStart(2, '0');
  const dd = String(nowDate.getDate()).padStart(2, '0');
  const date = `${yyyy}-${mm}-${dd}`;

  const projects = state.projects.slice(0, WALL_MAX_PROJECTS);
  const activeProjects = projects.filter((p) => p.open_threads > 0 || p.running_turns > 0).length;
  const runningTurns = projects.reduce((acc, p) => acc + Math.max(0, p.running_turns), 0);
  const sharedThreads = state.threads.length;

  const schedule: WallScheduleEntry[] = [];
  const winStart = (queue?.heavy_window_start ?? '').trim();
  const winEnd = (queue?.heavy_window_end ?? '').trim();
  if (winStart && winEnd) {
    schedule.push({
      kind: 'exclusive_window',
      label: translate(locale, 'wall.footer.window', { start: winStart, end: winEnd }),
      scheduled_at: winStart
    });
  }
  schedule.push({
    kind: 'wall_reload',
    label: locale === 'zh-Hans' ? '电视墙夜间清洁重载' : 'Nightly wall clean reload',
    scheduled_at: WALL_NIGHTLY_RELOAD_TIME
  });

  return {
    day_summary: {
      date,
      active_projects: activeProjects,
      shared_threads_live: sharedThreads,
      running_turns: runningTurns,
      builds_queued: queue?.length ?? 0
    },
    tomorrow_schedule: schedule
  };
}

/** Compute top-line header counts from projects and filtered shared threads. */
export interface WallHeaderCounts {
  readonly projectsRunning: number;
  readonly agentsWorking: number;
  readonly threadsLive: number;
  readonly peopleOnline: number;
}

export function computeWallHeaderCounts(
  projects: readonly WallProjectState[],
  sharedThreads: readonly WallThreadRenderInput[]
): WallHeaderCounts {
  const cappedProjects = projects.slice(0, WALL_MAX_PROJECTS);
  const activeProjectIds = new Set<string>();
  let agentsWorking = 0;

  for (const p of cappedProjects) {
    if (p.running_turns > 0 || p.open_threads > 0) {
      activeProjectIds.add(p.project_id);
    }
    agentsWorking += Math.max(0, p.running_turns);
  }

  const people = new Set<string>();
  let runningThreadsCount = 0;
  for (const t of sharedThreads) {
    const st = t.status.toLowerCase();
    if (st === 'running' || st === 'active' || st === 'waiting' || st === 'needs_input') {
      if (t.project_id) activeProjectIds.add(t.project_id);
      if (st === 'running' || st === 'active') {
        runningThreadsCount += 1;
      }
    }
    for (const name of t.active_member_names) {
      const clean = name.trim();
      if (clean) people.add(clean);
    }
  }

  return {
    projectsRunning: activeProjectIds.size,
    agentsWorking: Math.max(agentsWorking, runningThreadsCount),
    threadsLive: sharedThreads.length,
    peopleOnline: people.size
  };
}
