// Design tokens & icon helpers wrapping generated `tokens.css`, `icons.svg`, `icons.ts`
// (Dev Plan §14.2, ADR 0060). Zero hardcoded colours, font sizes, or radii.

import './tokens.css';
import iconsSpriteSvg from './icons.svg?raw';
import { get, writable, type Readable } from 'svelte/store';
import {
  GUILD_ICONS,
  GUILD_ICON_META,
  type GuildIconMeta,
  type GuildIconName
} from './icons';

export { GUILD_ICONS, GUILD_ICON_META, iconsSpriteSvg, type GuildIconMeta, type GuildIconName };

export type ThemePreference = 'system' | 'light' | 'dark';
export type ResolvedTheme = 'light' | 'dark';

const THEME_STORAGE_KEY = 'guildhall.web.theme';

function readSavedTheme(): ThemePreference {
  if (typeof localStorage === 'undefined') return 'system';
  try {
    const v = localStorage.getItem(THEME_STORAGE_KEY);
    if (v === 'light' || v === 'dark' || v === 'system') return v;
  } catch {
    // Ignore storage errors.
  }
  return 'system';
}

export function resolveTheme(pref: ThemePreference): ResolvedTheme {
  if (pref === 'light' || pref === 'dark') return pref;
  if (typeof window !== 'undefined' && typeof window.matchMedia === 'function') {
    return window.matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light';
  }
  return 'light';
}

export function applyThemeToDocument(pref: ThemePreference): void {
  if (typeof document === 'undefined' || !document.documentElement) return;
  if (pref === 'system') {
    delete document.documentElement.dataset.theme;
  } else {
    document.documentElement.dataset.theme = pref;
  }
}

export interface ThemeStore extends Readable<ThemePreference> {
  set(pref: ThemePreference): void;
  cycle(): ThemePreference;
  current(): ThemePreference;
  resolved(): ResolvedTheme;
}

export function createThemeStore(initial?: ThemePreference): ThemeStore {
  const start = initial ?? readSavedTheme();
  const inner = writable<ThemePreference>(start);
  applyThemeToDocument(start);

  function set(pref: ThemePreference): void {
    inner.set(pref);
    applyThemeToDocument(pref);
    if (typeof localStorage !== 'undefined') {
      try {
        localStorage.setItem(THEME_STORAGE_KEY, pref);
      } catch {
        // Ignore storage errors.
      }
    }
  }

  function cycle(): ThemePreference {
    const cur = get(inner);
    const next: ThemePreference = cur === 'system' ? 'light' : cur === 'light' ? 'dark' : 'system';
    set(next);
    return next;
  }

  return {
    subscribe: inner.subscribe,
    set,
    cycle,
    current: () => get(inner),
    resolved: () => resolveTheme(get(inner))
  };
}

export const themeStore = createThemeStore();
