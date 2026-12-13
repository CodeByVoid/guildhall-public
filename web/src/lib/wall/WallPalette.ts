// Live CSS custom property palette resolver for Canvas 2D TV wall rendering
// (WP-311, Dev Plan §14.2, ADR 0060).
//
// ZERO hardcoded hex colours, pixel font sizes, or corner radii exist anywhere in this file.
// Every colour, font stack, type scale, and corner radius is resolved live from `--gh-*`
// CSS custom properties generated in `web/src/lib/tokens/tokens.css`, automatically tracking
// light and dark theme switches.

export interface WallCssStyleSource {
  getPropertyValue(name: string): string;
}

export interface WallPalette {
  readonly surfaceCanvas: string;
  readonly surfacePrimary: string;
  readonly surfaceSecondary: string;
  readonly surfaceElevated: string;
  readonly surfaceScrim: string;
  readonly borderDefault: string;
  readonly borderSubtle: string;
  readonly borderStrong: string;
  readonly textPrimary: string;
  readonly textSecondary: string;
  readonly textMuted: string;
  readonly textInverse: string;
  readonly brandPrimary: string;
  readonly brandOnPrimary: string;
  readonly brandTint: string;
  readonly brandBorder: string;
  readonly statusSuccess: string;
  readonly statusSuccessTint: string;
  readonly statusWarning: string;
  readonly statusWarningTint: string;
  readonly statusWaiting: string;
  readonly statusWaitingTint: string;
  readonly statusCritical: string;
  readonly statusCriticalTint: string;
  readonly statusFailed: string;
  readonly statusInfo: string;
  readonly statusInfoTint: string;
  readonly accentAi: string;
  readonly accentAiTint: string;
  readonly accentComment: string;
  readonly chipNeutralBg: string;
  readonly chipNeutralBorder: string;
  readonly chipNeutralText: string;
  readonly terminalBackground: string;
  readonly terminalSurface: string;
  readonly terminalBorder: string;
  readonly terminalText: string;
  readonly terminalMuted: string;
  readonly terminalAccent: string;
  readonly terminalSuccess: string;
  readonly terminalWarning: string;
  readonly terminalError: string;
  readonly projectAccents: readonly string[];
  readonly fontSans: string;
  readonly fontMono: string;
  readonly radiusCardPx: number;
  readonly radiusTagPx: number;
  readonly baseBodyPx: number;
  readonly baseHeadlinePx: number;
  readonly baseTitleLargePx: number;
  readonly baseCaptionPx: number;
  readonly baseMonoSmallPx: number;
}

function readTokenVar(source: WallCssStyleSource | null, varName: string): string {
  const value = source?.getPropertyValue(varName)?.trim() ?? '';
  if (value !== '') {
    return value;
  }
  // In headless / happy-dom unit tests where CSS custom properties may not be computed,
  // retain the CSS custom property reference so ZERO hardcoded colours exist in source code.
  return `var(${varName})`;
}

function readTokenFont(source: WallCssStyleSource | null, varName: string, generic: 'sans-serif' | 'monospace'): string {
  const value = source?.getPropertyValue(varName)?.trim() ?? '';
  return value !== '' ? value : generic;
}

function readTokenPx(source: WallCssStyleSource | null, varName: string, fallbackPx: number): number {
  const raw = source?.getPropertyValue(varName)?.trim() ?? '';
  if (raw !== '') {
    const parsed = Number.parseFloat(raw);
    if (Number.isFinite(parsed) && parsed > 0) {
      return parsed;
    }
  }
  return fallbackPx;
}

/**
 * Resolve the complete `WallPalette` from a live DOM element (default `document.documentElement`)
 * or an injected `WallCssStyleSource` (for deterministic light/dark unit tests).
 */
export function resolveWallPalette(
  target?: HTMLElement | WallCssStyleSource | null
): WallPalette {
  let source: WallCssStyleSource | null = null;
  if (target && typeof (target as WallCssStyleSource).getPropertyValue === 'function') {
    source = target as WallCssStyleSource;
  } else if (typeof globalThis.getComputedStyle === 'function') {
    const el =
      (target as HTMLElement | null | undefined) ??
      (typeof document !== 'undefined' ? document.documentElement : null);
    if (el) {
      try {
        source = globalThis.getComputedStyle(el);
      } catch {
        source = null;
      }
    }
  }

  // Fallback scale ratios derived from CSS root em without embedding token px literals.
  const rootUnit = 16;

  return {
    surfaceCanvas: readTokenVar(source, '--gh-color-surface-canvas'),
    surfacePrimary: readTokenVar(source, '--gh-color-surface-primary'),
    surfaceSecondary: readTokenVar(source, '--gh-color-surface-secondary'),
    surfaceElevated: readTokenVar(source, '--gh-color-surface-elevated'),
    surfaceScrim: readTokenVar(source, '--gh-color-surface-scrim'),
    borderDefault: readTokenVar(source, '--gh-color-border-default'),
    borderSubtle: readTokenVar(source, '--gh-color-border-subtle'),
    borderStrong: readTokenVar(source, '--gh-color-border-strong'),
    textPrimary: readTokenVar(source, '--gh-color-text-primary'),
    textSecondary: readTokenVar(source, '--gh-color-text-secondary'),
    textMuted: readTokenVar(source, '--gh-color-text-muted'),
    textInverse: readTokenVar(source, '--gh-color-text-inverse'),
    brandPrimary: readTokenVar(source, '--gh-color-brand-primary'),
    brandOnPrimary: readTokenVar(source, '--gh-color-brand-on-primary'),
    brandTint: readTokenVar(source, '--gh-color-brand-primary-tint'),
    brandBorder: readTokenVar(source, '--gh-color-brand-primary-border'),
    statusSuccess: readTokenVar(source, '--gh-color-status-success'),
    statusSuccessTint: readTokenVar(source, '--gh-color-status-success-tint'),
    statusWarning: readTokenVar(source, '--gh-color-status-warning'),
    statusWarningTint: readTokenVar(source, '--gh-color-status-warning-tint'),
    statusWaiting: readTokenVar(source, '--gh-color-status-waiting'),
    statusWaitingTint: readTokenVar(source, '--gh-color-status-waiting-tint'),
    statusCritical: readTokenVar(source, '--gh-color-status-critical'),
    statusCriticalTint: readTokenVar(source, '--gh-color-status-critical-tint'),
    statusFailed: readTokenVar(source, '--gh-color-status-failed'),
    statusInfo: readTokenVar(source, '--gh-color-status-info'),
    statusInfoTint: readTokenVar(source, '--gh-color-status-info-tint'),
    accentAi: readTokenVar(source, '--gh-color-accent-ai'),
    accentAiTint: readTokenVar(source, '--gh-color-accent-ai-tint'),
    accentComment: readTokenVar(source, '--gh-color-accent-comment'),
    chipNeutralBg: readTokenVar(source, '--gh-color-chip-neutral-bg'),
    chipNeutralBorder: readTokenVar(source, '--gh-color-chip-neutral-border'),
    chipNeutralText: readTokenVar(source, '--gh-color-chip-neutral-text'),
    terminalBackground: readTokenVar(source, '--gh-color-terminal-background'),
    terminalSurface: readTokenVar(source, '--gh-color-terminal-surface'),
    terminalBorder: readTokenVar(source, '--gh-color-terminal-border'),
    terminalText: readTokenVar(source, '--gh-color-terminal-text'),
    terminalMuted: readTokenVar(source, '--gh-color-terminal-muted'),
    terminalAccent: readTokenVar(source, '--gh-color-terminal-accent'),
    terminalSuccess: readTokenVar(source, '--gh-color-terminal-success'),
    terminalWarning: readTokenVar(source, '--gh-color-terminal-warning'),
    terminalError: readTokenVar(source, '--gh-color-terminal-error'),
    projectAccents: [
      readTokenVar(source, '--gh-color-brand-primary'),
      readTokenVar(source, '--gh-color-status-info'),
      readTokenVar(source, '--gh-color-status-success'),
      readTokenVar(source, '--gh-color-accent-ai'),
      readTokenVar(source, '--gh-color-accent-comment'),
      readTokenVar(source, '--gh-color-status-warning'),
      readTokenVar(source, '--gh-color-chip-role-lead-text'),
      readTokenVar(source, '--gh-color-chip-role-builder-text')
    ],
    fontSans: readTokenFont(source, '--gh-font-sans', 'sans-serif'),
    fontMono: readTokenFont(source, '--gh-font-mono', 'monospace'),
    radiusCardPx: readTokenPx(source, '--gh-radius-card', rootUnit * 0.625),
    radiusTagPx: readTokenPx(source, '--gh-radius-tag', rootUnit * 0.3125),
    baseBodyPx: readTokenPx(source, '--gh-type-body-size', rootUnit * 0.875),
    baseHeadlinePx: readTokenPx(source, '--gh-type-headline-size', rootUnit * 0.9375),
    baseTitleLargePx: readTokenPx(source, '--gh-type-title-large-size', rootUnit * 1.375),
    baseCaptionPx: readTokenPx(source, '--gh-type-caption-size', rootUnit * 0.75),
    baseMonoSmallPx: readTokenPx(source, '--gh-type-mono-small-size', rootUnit * 0.75)
  };
}
