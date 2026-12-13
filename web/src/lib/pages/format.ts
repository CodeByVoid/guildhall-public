// Zero-proto formatting helpers shared across WP-161 H5 routes.
// Enforces:
//   - R50: null/undefined budget caps always render `budget.unlimited` ("Unlimited" / "无限制")
//   - R45: Windows signing labels ("Unsigned" / "Test-signed, internal only")
//   - R48: Queue position + nullable ETA, dynamic {start}/{end}/{countdown} window text
//   - R22: `en` and `zh-Hans` formatting

import {
  formatClockTime,
  formatCountdown,
  formatShortDate,
  translate,
  type Locale
} from '$lib/l10n';

export interface RouteDisplayInput {
  readonly kind?: number | string;
  readonly nodeName?: string;
  readonly node_name?: string;
  readonly cloudRunnerName?: string;
  readonly cloud_runner_name?: string;
  readonly label?: string;
}

/** Format a build job route into canonical localized text (`hub`, `node: X`, `cloud: Y`, window). */
export function formatRouteLabel(route: RouteDisplayInput | null | undefined, locale: Locale): string {
  if (!route) return translate(locale, 'job.route.hub');
  const kind = route.kind;
  const nodeName = route.nodeName || route.node_name || '';
  const cloudName = route.cloudRunnerName || route.cloud_runner_name || '';

  if (kind === 2 || kind === 'ROUTE_KIND_NODE' || route.label?.startsWith('node:')) {
    const name = nodeName || route.label?.replace(/^node:\s*/i, '') || 'node';
    return translate(locale, 'job.route.node', { name });
  }
  if (kind === 4 || kind === 'ROUTE_KIND_CLOUD' || route.label?.startsWith('cloud:')) {
    const runner = cloudName || route.label?.replace(/^cloud:\s*/i, '') || 'cloud';
    return translate(locale, 'job.route.cloud', { runner });
  }
  if (kind === 3 || kind === 'ROUTE_KIND_WINDOW') {
    return translate(locale, 'job.route.window');
  }
  if (route.label) return route.label;
  return translate(locale, 'job.route.hub');
}

/** Format micro-currency budget cap. Null/undefined ALWAYS returns localized "Unlimited" (R50). */
export function formatBudgetCap(
  capMicro: bigint | number | null | undefined,
  locale: Locale,
  currencySymbol = '$'
): string {
  if (capMicro === null || capMicro === undefined) {
    return translate(locale, 'budget.unlimited');
  }
  const value = Number(capMicro) / 1_000_000;
  return `${currencySymbol}${value.toFixed(2)}`;
}

/** Format micro-currency spend value. */
export function formatCostMicro(
  costMicro: bigint | number | null | undefined,
  currencySymbol = '$'
): string {
  if (costMicro === null || costMicro === undefined) return `${currencySymbol}0.00`;
  const value = Number(costMicro) / 1_000_000;
  if (value > 0 && value < 0.01) return `${currencySymbol}${value.toFixed(4)}`;
  return `${currencySymbol}${value.toFixed(2)}`;
}

/** Format a Windows or generic SignedWith summary label (R45). */
export function formatSigningLabel(
  signedWith: { readonly appKey?: string; readonly method?: string; readonly label?: string; readonly devinfoCommit?: string } | null | undefined,
  locale: Locale
): string {
  if (!signedWith) return '';
  const rawLabel = (signedWith.label || '').toLowerCase();
  if (rawLabel === 'unsigned' || rawLabel === 'none') {
    return translate(locale, 'signing.windows.unsigned');
  }
  if (rawLabel === 'test_signed' || rawLabel === 'self_signed_test') {
    return translate(locale, 'signing.windows.testSigned');
  }
  const parts: string[] = [];
  if (signedWith.method) parts.push(signedWith.method);
  else if (signedWith.label) parts.push(signedWith.label);
  if (signedWith.appKey) parts.push(signedWith.appKey);
  if (signedWith.devinfoCommit) {
    parts.push(signedWith.devinfoCommit.slice(0, 8));
  }
  return parts.join(' · ');
}

/** Format a queue position + optional ETA timestamp (R48: no ETA when absent). */
export function formatQueuePositionEta(
  position: number,
  etaAtMs: number | null | undefined,
  locale: Locale,
  clock24h = true
): string {
  const pos = Math.max(1, position);
  if (etaAtMs && etaAtMs > 0) {
    const time = formatClockTime(etaAtMs, locale, clock24h);
    return translate(locale, 'queue.eta.position', { n: pos, time });
  }
  return translate(locale, 'queue.eta.noEstimate', { n: pos });
}

/** Format duration between two Unix ms timestamps. */
export function formatDurationMs(startedAt: number | null | undefined, endedAt: number | null | undefined): string {
  if (!startedAt || startedAt <= 0) return '—';
  const end = endedAt && endedAt > 0 ? endedAt : Date.now();
  const secs = Math.max(0, Math.round((end - startedAt) / 1000));
  if (secs < 60) return `${secs}s`;
  const mins = Math.floor(secs / 60);
  const remS = secs % 60;
  if (mins < 60) return `${mins}m ${remS}s`;
  const hrs = Math.floor(mins / 60);
  return `${hrs}h ${mins % 60}m`;
}

/** Format date + clock time cleanly for lists. */
export function formatDateTime(unixMs: number | bigint | null | undefined, locale: Locale, clock24h = true): string {
  if (!unixMs) return '—';
  const num = Number(unixMs);
  if (!Number.isFinite(num) || num <= 0) return '—';
  return `${formatShortDate(num, locale)} ${formatClockTime(num, locale, clock24h)}`;
}

/** Format a remaining duration for window banners using `$lib/l10n`. */
export function formatRemainingCountdown(remainingMs: number | null | undefined, locale: Locale): string {
  if (remainingMs === null || remainingMs === undefined) return '';
  return formatCountdown(remainingMs, locale);
}

/** Parse P3 PR test summary metadata from a daily-log PR entry body if present. */
export interface PrTestSummary {
  readonly passed: number;
  readonly failed: number;
  readonly skipped: number;
  readonly suite: string;
}

export function extractPrTestSummary(body: string): PrTestSummary | null {
  if (!body) return null;
  // Matches patterns like "tests: 42 passed, 0 failed" or "42 passed / 1 failed (3 skipped)"
  const passMatch = body.match(/(\d+)\s+passed/i);
  const failMatch = body.match(/(\d+)\s+failed/i);
  if (!passMatch && !failMatch) return null;
  const skipMatch = body.match(/(\d+)\s+skipped/i);
  const suiteMatch = body.match(/(?:suite|tests?)\s*[:(]\s*([A-Za-z0-9._ /-]{2,32})/i);
  return {
    passed: passMatch ? Number(passMatch[1]) : 0,
    failed: failMatch ? Number(failMatch[1]) : 0,
    skipped: skipMatch ? Number(skipMatch[1]) : 0,
    suite: suiteMatch ? suiteMatch[1].trim() : ''
  };
}

/** Check if a backend identifier represents a coding executor (shows "Coder" chip in P05). */
export function isCoderBackend(backend: string | null | undefined): boolean {
  if (!backend) return false;
  const lower = backend.toLowerCase();
  return lower.includes('claude') || lower.includes('codex') || lower.startsWith('acp');
}

/** Format ISO YYYY-MM-DD for a local Date. */
export function toDateInputValue(d: Date): string {
  const y = d.getFullYear();
  const m = String(d.getMonth() + 1).padStart(2, '0');
  const day = String(d.getDate()).padStart(2, '0');
  return `${y}-${m}-${day}`;
}

/** Shift an ISO YYYY-MM-DD date string by delta days. */
export function shiftDateIso(dateIso: string, deltaDays: number): string {
  const [y, m, d] = dateIso.split('-').map(Number);
  if (!y || !m || !d) return dateIso;
  const next = new Date(y, m - 1, d + deltaDays);
  return toDateInputValue(next);
}

/** Format binary byte counts (KiB/MiB/GiB; AGENTS.md: sizes are binary). */
export function formatBinaryBytes(bytes: bigint | number | null | undefined): string {
  if (bytes === null || bytes === undefined) return '—';
  const n = Number(bytes);
  if (!Number.isFinite(n) || n < 0) return '—';
  if (n < 1024) return `${Math.round(n)} B`;
  const kib = n / 1024;
  if (kib < 1024) return `${kib.toFixed(1)} KiB`;
  const mib = kib / 1024;
  if (mib < 1024) return `${mib.toFixed(1)} MiB`;
  return `${(mib / 1024).toFixed(2)} GiB`;
}

/** Safely parse JSON object fields (e.g. BacklogItem.fieldsJson). */
export function parseFieldsJson(raw: string | null | undefined): Record<string, unknown> {
  if (!raw || raw.trim() === '') return {};
  try {
    const parsed = JSON.parse(raw);
    if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
      return parsed as Record<string, unknown>;
    }
  } catch {
    // Ignore malformed JSON and treat as empty fields.
  }
  return {};
}
