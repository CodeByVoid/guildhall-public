// Reactive l10n layer wrapping generated `src/lib/l10n/gen/messages.ts`
// (Dev Plan §11.3, §14.3, R22, ADR 0065).
// Strictly enforces `en` and `zh-Hans` only — never `zh-CN`.

import { derived, get, writable, type Readable } from 'svelte/store';
import {
  LOCALES,
  messages,
  t as formatMessage,
  type Locale,
  type MessageCatalog,
  type MessageKey,
  type MessageParams
} from './gen/messages';

export { LOCALES, messages, type Locale, type MessageCatalog, type MessageKey, type MessageParams };

const LOCALE_STORAGE_KEY = 'guildhall.web.locale';

/**
 * Normalize any browser/header/legacy locale tag to a valid Guild Hall Locale (`en` or `zh-Hans`).
 * Maps legacy `zh-CN` / `zh` tags to `zh-Hans` per Dev Plan §0.4 R22.
 */
export function normalizeLocale(raw: string | null | undefined): Locale {
  if (!raw) return 'en';
  const lower = raw.trim().toLowerCase().replaceAll('_', '-');
  if (lower === 'zh-hans' || lower === 'zh' || lower.startsWith('zh-hans-') || lower === 'zh-cn' || lower === 'zh-sg') {
    return 'zh-Hans';
  }
  return 'en';
}

function detectInitialLocale(): Locale {
  if (typeof localStorage !== 'undefined') {
    try {
      const saved = localStorage.getItem(LOCALE_STORAGE_KEY);
      if (saved) return normalizeLocale(saved);
    } catch {
      // Ignore storage access errors in restricted webviews.
    }
  }
  if (typeof navigator !== 'undefined' && navigator.language) {
    return normalizeLocale(navigator.language);
  }
  return 'en';
}

function syncDocumentLang(loc: Locale): void {
  if (typeof document !== 'undefined' && document.documentElement) {
    document.documentElement.lang = loc;
  }
}

export interface LocaleStore extends Readable<Locale> {
  set(next: Locale | string): void;
  toggle(): Locale;
  current(): Locale;
}

export function createLocaleStore(initial?: Locale): LocaleStore {
  const start = initial ? normalizeLocale(initial) : detectInitialLocale();
  const inner = writable<Locale>(start);
  syncDocumentLang(start);

  function set(next: Locale | string): void {
    const normalized = normalizeLocale(next);
    inner.set(normalized);
    syncDocumentLang(normalized);
    if (typeof localStorage !== 'undefined') {
      try {
        localStorage.setItem(LOCALE_STORAGE_KEY, normalized);
      } catch {
        // Ignore storage errors.
      }
    }
  }

  function toggle(): Locale {
    const next: Locale = get(inner) === 'en' ? 'zh-Hans' : 'en';
    set(next);
    return next;
  }

  return {
    subscribe: inner.subscribe,
    set,
    toggle,
    current: () => get(inner)
  };
}

export const localeStore = createLocaleStore();

/** Translate a catalog key for a given locale with compile-time parameter checking. */
export function translate<K extends MessageKey>(
  locale: Locale,
  key: K,
  ...args: MessageParams[K] extends Record<string, never> ? [] : [params: MessageParams[K]]
): string {
  return formatMessage(locale, key, ...args);
}

export type TranslateFn = <K extends MessageKey>(
  key: K,
  ...args: MessageParams[K] extends Record<string, never> ? [] : [params: MessageParams[K]]
) => string;

/** Reactive translator store: `$t('hub.status.unreachable.chip')`. */
export const tStore: Readable<TranslateFn> = derived(localeStore, ($locale): TranslateFn => {
  const fn: TranslateFn = <K extends MessageKey>(
    key: K,
    ...args: MessageParams[K] extends Record<string, never> ? [] : [params: MessageParams[K]]
  ): string => formatMessage($locale, key, ...args);
  return fn;
});

/**
 * Format a timestamp as a local clock time following Dev Plan §14.3 rules:
 * Chinese (`zh-Hans`) always uses 24-hour time; English respects `clock24h`.
 */
export function formatClockTime(
  unixMs: number,
  locale: Locale,
  clock24h = true,
  timeZone?: string
): string {
  const hour12 = locale === 'zh-Hans' ? false : !clock24h;
  try {
    return new Intl.DateTimeFormat(locale, {
      hour: '2-digit',
      minute: '2-digit',
      hour12,
      ...(timeZone ? { timeZone } : {})
    }).format(new Date(unixMs));
  } catch {
    const d = new Date(unixMs);
    const hh = String(d.getHours()).padStart(2, '0');
    const mm = String(d.getMinutes()).padStart(2, '0');
    return `${hh}:${mm}`;
  }
}

/** Format a short date (`Dec 11` in en, `12月11日` in zh-Hans, Dev Plan §14.3). */
export function formatShortDate(unixMs: number, locale: Locale, timeZone?: string): string {
  try {
    return new Intl.DateTimeFormat(locale, {
      month: 'short',
      day: 'numeric',
      ...(timeZone ? { timeZone } : {})
    }).format(new Date(unixMs));
  } catch {
    const d = new Date(unixMs);
    return locale === 'zh-Hans'
      ? `${d.getMonth() + 1}月${d.getDate()}日`
      : `${d.getMonth() + 1}/${d.getDate()}`;
  }
}

/** Format a remaining duration for `{countdown}` placeholders using the catalog keys. */
export function formatCountdown(remainingMs: number, locale: Locale): string {
  const clamped = Math.max(0, remainingMs);
  const totalMinutes = Math.ceil(clamped / 60_000);
  if (totalMinutes >= 60) {
    const h = Math.floor(totalMinutes / 60);
    const m = totalMinutes % 60;
    return formatMessage(locale, 'window.countdown.hours', { h, m });
  }
  return formatMessage(locale, 'window.countdown.minutes', { m: Math.max(1, totalMinutes) });
}
