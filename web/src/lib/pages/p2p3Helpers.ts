// Zero-proto parsing, analytics, and formatting helpers for WP-222 & WP-309 H5 pages.
// Keeps route chunks compact and strictly enforces D2 private-thread exclusion and V6 rules.

import type { Locale } from '$lib/l10n';

// ---------- Structured Markdown parser (XSS-safe: returns data, never raw HTML) ----------

export interface MarkdownSection {
  readonly heading: string;
  readonly paragraphs: readonly string[];
  readonly bullets: readonly string[];
}

export interface ParsedBriefMarkdown {
  readonly title: string;
  readonly headline: string;
  readonly highlights: readonly string[];
  readonly blockers: readonly string[];
  readonly activeThreads: readonly string[];
  readonly upcoming: readonly string[];
  readonly extraSections: readonly MarkdownSection[];
}

/** Parse Guild Hall reporter Markdown (`### Heading`, `**Section**`, `- item`) into structured blocks. */
export function parseReportMarkdown(markdown: string | null | undefined): {
  readonly title: string;
  readonly intro: readonly string[];
  readonly sections: readonly MarkdownSection[];
} {
  if (!markdown || !markdown.trim()) {
    return { title: '', intro: [], sections: [] };
  }

  let title = '';
  const intro: string[] = [];
  const sections: { heading: string; paragraphs: string[]; bullets: string[] }[] = [];
  let current: { heading: string; paragraphs: string[]; bullets: string[] } | null = null;

  for (const rawLine of markdown.replace(/\r\n/g, '\n').split('\n')) {
    const line = rawLine.trim();
    if (!line) continue;

    // Top-level heading (`# ...`, `## ...`, `### ...`)
    const hMatch = line.match(/^#{1,4}\s+(.+)$/);
    if (hMatch) {
      const text = hMatch[1].trim();
      if (!title) {
        title = text;
      } else {
        current = { heading: text, paragraphs: [], bullets: [] };
        sections.push(current);
      }
      continue;
    }

    // Bold section label (`**Highlights**`, `**Blockers**`, etc.)
    const boldHeadingMatch = line.match(/^\*\*([^*]{2,64})\*\*:?\s*$/);
    if (boldHeadingMatch) {
      current = { heading: boldHeadingMatch[1].trim(), paragraphs: [], bullets: [] };
      sections.push(current);
      continue;
    }

    // Bullet item (`- ...` or `* ...`)
    const bulletMatch = line.match(/^[-*]\s+(.+)$/);
    if (bulletMatch) {
      const item = bulletMatch[1].trim();
      if (current) {
        current.bullets.push(item);
      } else {
        current = { heading: '', paragraphs: [], bullets: [item] };
        sections.push(current);
      }
      continue;
    }

    if (current) {
      current.paragraphs.push(line);
    } else {
      intro.push(line);
    }
  }

  return { title, intro, sections };
}

/** Extract structured P23 Morning Brief sections from `Report.bodyMarkdown`. */
export function parseMorningBriefMarkdown(markdown: string | null | undefined): ParsedBriefMarkdown {
  const parsed = parseReportMarkdown(markdown);
  const highlights: string[] = [];
  const blockers: string[] = [];
  const activeThreads: string[] = [];
  const upcoming: string[] = [];
  const extraSections: MarkdownSection[] = [];

  const isEmptySentinel = (v: string) => {
    const low = v.trim().toLowerCase();
    return low === 'none' || low === 'none.' || low === '无' || low === '暂无';
  };

  for (const sec of parsed.sections) {
    const h = sec.heading.toLowerCase();
    const items = [...sec.bullets, ...sec.paragraphs].filter((s) => !isEmptySentinel(s));
    if (h.includes('highlight') || h.includes('要点')) {
      highlights.push(...items);
    } else if (
      h.includes('blocker') ||
      h.includes('attention') ||
      h.includes('stalled') ||
      h.includes('risk') ||
      h.includes('阻塞') ||
      h.includes('关注')
    ) {
      blockers.push(...items);
    } else if (h.includes('active thread') || h.includes('活跃线程') || h.includes('in progress')) {
      activeThreads.push(...items);
    } else if (h.includes('upcoming') || h.includes('next') || h.includes('计划')) {
      upcoming.push(...items);
    } else if (items.length > 0 || sec.heading) {
      extraSections.push(sec);
    }
  }

  return {
    title: parsed.title,
    headline: parsed.intro.join(' '),
    highlights,
    blockers,
    activeThreads,
    upcoming,
    extraSections
  };
}

// ---------- Active time & lag formatters ----------

/** Format active minutes into localized duration (`2h 15m` / `2 小时 15 分钟`). */
export function formatActiveMinutes(minutes: number | null | undefined, locale: Locale): string {
  const mins = Math.max(0, Math.round(Number(minutes ?? 0)));
  if (mins === 0) {
    return locale === 'zh-Hans' ? '0 分钟' : '0m';
  }
  const hrs = Math.floor(mins / 60);
  const rem = mins % 60;
  if (locale === 'zh-Hans') {
    if (hrs === 0) return `${rem} 分钟`;
    if (rem === 0) return `${hrs} 小时`;
    return `${hrs} 小时 ${rem} 分钟`;
  }
  if (hrs === 0) return `${rem}m`;
  if (rem === 0) return `${hrs}h`;
  return `${hrs}h ${rem}m`;
}

/** Format large token counts cleanly (`12.4k`, `1.25M`). */
export function formatTokenCount(tokens: bigint | number | null | undefined): string {
  const n = Number(tokens ?? 0);
  if (!Number.isFinite(n) || n <= 0) return '0';
  if (n < 1_000) return String(Math.round(n));
  if (n < 1_000_000) return `${(n / 1_000).toFixed(1)}k`;
  return `${(n / 1_000_000).toFixed(2)}M`;
}

/** Compute percentile (p50, p95, etc.) on positive numeric millisecond samples. */
export function computePercentileMs(samples: readonly number[], percentile: number): number | null {
  const valid = samples.filter((n) => Number.isFinite(n) && n >= 0).sort((a, b) => a - b);
  if (valid.length === 0) return null;
  const rank = Math.ceil((percentile / 100) * valid.length) - 1;
  const idx = Math.max(0, Math.min(valid.length - 1, rank));
  return valid[idx];
}

/** Format a millisecond latency value cleanly (`450 ms`, `12s`, `3m 15s`). */
export function formatLatencyMs(ms: number | null | undefined): string {
  if (ms === null || ms === undefined || !Number.isFinite(ms) || ms < 0) return '—';
  if (ms < 1000) return `${Math.round(ms)} ms`;
  const secs = Math.round(ms / 1000);
  if (secs < 60) return `${secs}s`;
  const mins = Math.floor(secs / 60);
  const remS = secs % 60;
  if (mins < 60) return `${mins}m ${remS}s`;
  const hrs = Math.floor(mins / 60);
  return `${hrs}h ${mins % 60}m`;
}

/** Format Git archive lag seconds cleanly (flags > 24 h as stale per WP-189/WP-301). */
export function formatArchiveLag(
  lagSeconds: bigint | number | null | undefined,
  locale: Locale
): { readonly text: string; readonly stale: boolean } {
  if (lagSeconds === null || lagSeconds === undefined) {
    return { text: '—', stale: false };
  }
  const secs = Math.max(0, Number(lagSeconds));
  const stale = secs > 24 * 3600;
  if (secs < 60) {
    return { text: locale === 'zh-Hans' ? `${secs} 秒` : `${secs}s`, stale };
  }
  const mins = Math.floor(secs / 60);
  if (mins < 60) {
    return { text: locale === 'zh-Hans' ? `${mins} 分钟` : `${mins}m`, stale };
  }
  const hrs = Math.floor(mins / 60);
  if (hrs < 48) {
    const remM = mins % 60;
    return {
      text:
        locale === 'zh-Hans'
          ? remM > 0
            ? `${hrs} 小时 ${remM} 分钟`
            : `${hrs} 小时`
          : remM > 0
            ? `${hrs}h ${remM}m`
            : `${hrs}h`,
      stale
    };
  }
  const days = Math.floor(hrs / 24);
  return { text: locale === 'zh-Hans' ? `${days} 天` : `${days}d`, stale };
}

/** Validate 64-char hex SHA-256 digest and produce a short display slice. */
export function inspectSha256(digest: string | null | undefined): {
  readonly valid: boolean;
  readonly short: string;
  readonly full: string;
} {
  const clean = (digest ?? '').trim().toLowerCase();
  const valid = /^[0-9a-f]{64}$/.test(clean);
  if (!clean) return { valid: false, short: '', full: '' };
  return {
    valid,
    short: clean.length > 16 ? `${clean.slice(0, 12)}…${clean.slice(-6)}` : clean,
    full: clean
  };
}

// ---------- Automation definition_json parser (matches backend/internal/automation/types.go) ----------

export interface ParsedTriggerSpec {
  readonly kind: string;
  readonly cron?: string;
  readonly cadence?: string;
  readonly hour?: number;
  readonly minute?: number;
  readonly weekday?: string;
  readonly intervalSeconds?: number;
  readonly timezone?: string;
  readonly eventType?: string;
  readonly repositoryId?: string;
  readonly branch?: string;
  readonly filter?: Readonly<Record<string, string>>;
}

export interface ParsedStepSpec {
  readonly id: string;
  readonly name: string;
  readonly kind: string;
  readonly profile?: string;
  readonly prompt?: string;
  readonly skills?: readonly string[];
  readonly dataClass?: string;
  readonly buildKind?: string;
  readonly cmd?: string;
  readonly cwdRel?: string;
  readonly repositoryId?: string;
  readonly branch?: string;
  readonly toolchain?: string;
  readonly priority?: string;
  readonly timeoutS?: number;
  readonly effectKind?: string;
  readonly effectTarget?: string;
}

export interface ParsedAutomationDefinition {
  readonly description: string;
  readonly triggers: readonly ParsedTriggerSpec[];
  readonly steps: readonly ParsedStepSpec[];
  readonly tags: readonly string[];
  readonly variables: Readonly<Record<string, string>>;
  readonly testedVersion: number;
}

export function parseAutomationDefinition(rawJson: string | null | undefined): ParsedAutomationDefinition {
  const empty: ParsedAutomationDefinition = {
    description: '',
    triggers: [],
    steps: [],
    tags: [],
    variables: {},
    testedVersion: 0
  };
  if (!rawJson || !rawJson.trim()) return empty;

  try {
    let parsed: Record<string, unknown> = JSON.parse(rawJson);
    let testedVersion = 0;

    // Transparently unwrap WP-302 definitionEnvelope if present.
    if (
      typeof parsed === 'object' &&
      parsed !== null &&
      typeof parsed.definition_json === 'string' &&
      parsed.definition_json.trim() !== ''
    ) {
      if (typeof parsed.tested_version === 'number') {
        testedVersion = parsed.tested_version;
      }
      parsed = JSON.parse(parsed.definition_json);
    }

    if (!parsed || typeof parsed !== 'object') return empty;

    const rawTriggers = Array.isArray(parsed.triggers) ? parsed.triggers : [];
    const triggers: ParsedTriggerSpec[] = rawTriggers
      .filter((t): t is Record<string, unknown> => Boolean(t && typeof t === 'object'))
      .map((t) => ({
        kind: String(t.kind ?? 'manual'),
        cron: typeof t.cron === 'string' ? t.cron : undefined,
        cadence: typeof t.cadence === 'string' ? t.cadence : undefined,
        hour: typeof t.hour === 'number' ? t.hour : undefined,
        minute: typeof t.minute === 'number' ? t.minute : undefined,
        weekday: typeof t.weekday === 'string' ? t.weekday : undefined,
        intervalSeconds: typeof t.interval_seconds === 'number' ? t.interval_seconds : undefined,
        timezone: typeof t.timezone === 'string' ? t.timezone : undefined,
        eventType: typeof t.event_type === 'string' ? t.event_type : undefined,
        repositoryId: typeof t.repository_id === 'string' ? t.repository_id : undefined,
        branch: typeof t.branch === 'string' ? t.branch : undefined,
        filter:
          t.filter && typeof t.filter === 'object' && !Array.isArray(t.filter)
            ? Object.fromEntries(
                Object.entries(t.filter as Record<string, unknown>).map(([k, v]) => [k, String(v)])
              )
            : undefined
      }));

    const rawSteps = Array.isArray(parsed.steps) ? parsed.steps : [];
    const steps: ParsedStepSpec[] = rawSteps
      .filter((s): s is Record<string, unknown> => Boolean(s && typeof s === 'object'))
      .map((s, idx) => ({
        id: typeof s.id === 'string' && s.id ? s.id : `step_${idx + 1}`,
        name: typeof s.name === 'string' && s.name ? s.name : `Step ${idx + 1}`,
        kind: typeof s.kind === 'string' && s.kind ? s.kind : 'hermes',
        profile: typeof s.profile === 'string' ? s.profile : undefined,
        prompt: typeof s.prompt === 'string' ? s.prompt : undefined,
        skills: Array.isArray(s.skills) ? s.skills.map(String) : undefined,
        dataClass: typeof s.data_class === 'string' ? s.data_class : undefined,
        buildKind: typeof s.build_kind === 'string' ? s.build_kind : undefined,
        cmd: typeof s.cmd === 'string' ? s.cmd : undefined,
        cwdRel: typeof s.cwd_rel === 'string' ? s.cwd_rel : undefined,
        repositoryId: typeof s.repository_id === 'string' ? s.repository_id : undefined,
        branch: typeof s.branch === 'string' ? s.branch : undefined,
        toolchain: typeof s.toolchain === 'string' ? s.toolchain : undefined,
        priority: typeof s.priority === 'string' ? s.priority : undefined,
        timeoutS: typeof s.timeout_s === 'number' ? s.timeout_s : undefined,
        effectKind: typeof s.effect_kind === 'string' ? s.effect_kind : undefined,
        effectTarget: typeof s.effect_target === 'string' ? s.effect_target : undefined
      }));

    const tags = Array.isArray(parsed.tags) ? parsed.tags.map(String) : [];
    const variables =
      parsed.variables && typeof parsed.variables === 'object' && !Array.isArray(parsed.variables)
        ? Object.fromEntries(
            Object.entries(parsed.variables as Record<string, unknown>).map(([k, v]) => [k, String(v)])
          )
        : {};

    return {
      description: typeof parsed.description === 'string' ? parsed.description : '',
      triggers,
      steps,
      tags,
      variables,
      testedVersion
    };
  } catch {
    return empty;
  }
}

/** Produce a compact human-readable summary of an automation's trigger list. */
export function summarizeTrigger(trigger: ParsedTriggerSpec): string {
  if (trigger.kind === 'schedule') {
    if (trigger.cron) return `schedule · ${trigger.cron}`;
    if (trigger.cadence) {
      const hh = trigger.hour !== undefined ? String(trigger.hour).padStart(2, '0') : '';
      const mm = trigger.minute !== undefined ? String(trigger.minute).padStart(2, '0') : '';
      const time = hh && mm ? ` ${hh}:${mm}` : '';
      return `schedule · ${trigger.cadence}${time}`;
    }
    return 'schedule';
  }
  if (trigger.eventType) {
    const branch = trigger.branch ? ` (${trigger.branch})` : '';
    return `${trigger.kind} · ${trigger.eventType}${branch}`;
  }
  if (trigger.branch) {
    return `${trigger.kind} · ${trigger.branch}`;
  }
  return trigger.kind;
}

// ---------- Library prompt/template parser (matches backend/internal/library/types.go) ----------

export interface ParsedLibraryTemplate {
  readonly id: string;
  readonly projectId: string;
  readonly kind: 'prompt' | 'workflow';
  readonly name: string;
  readonly description: string;
  readonly body: string;
  readonly tags: readonly string[];
  readonly variables: readonly string[];
  readonly version: number;
  readonly stars: number;
  readonly reuseCount: number;
  readonly successCount: number;
  readonly successRate: number;
}

/** Parse a `PromptItem` (either plain starred prompt or WP-302 `_tpl_v` template envelope). */
export function parseLibraryPromptItem(item: {
  readonly id: string;
  readonly projectId: string;
  readonly messageId: string;
  readonly text: string;
  readonly starredBy: readonly string[];
  readonly reuseCount: number;
  readonly successCount: number;
}): ParsedLibraryTemplate {
  let kind: 'prompt' | 'workflow' = 'prompt';
  let name = '';
  let description = '';
  let body = item.text || '';
  let tags: string[] = [];
  let variables: string[] = [];
  let version = 1;
  let stars = item.starredBy.length;

  // Check if `text` carries a structured JSON template payload or metadata.
  const trimmed = body.trim();
  if (trimmed.startsWith('{') && trimmed.endsWith('}')) {
    try {
      const obj = JSON.parse(trimmed) as Record<string, unknown>;
      if (typeof obj.name === 'string' && typeof obj.body === 'string') {
        name = obj.name;
        body = obj.body;
        if (obj.kind === 'workflow') kind = 'workflow';
        if (typeof obj.description === 'string') description = obj.description;
        if (Array.isArray(obj.tags)) tags = obj.tags.map(String);
        if (Array.isArray(obj.variables)) variables = obj.variables.map(String);
        if (typeof obj.version === 'number') version = obj.version;
      }
    } catch {
      // Plain text prompt.
    }
  }

  // Extract {{variable}} placeholders if none declared explicitly.
  if (variables.length === 0) {
    const found = new Set<string>();
    for (const m of body.matchAll(/\{\{\s*([A-Za-z0-9_.-]+)\s*\}\}/g)) {
      found.add(m[1]);
    }
    variables = [...found];
  }

  // Extract inline `#tag` tokens if none declared explicitly.
  if (tags.length === 0) {
    const foundTags = new Set<string>();
    for (const m of body.matchAll(/(?:^|\s)#([a-z][a-z0-9_-]{1,24})\b/g)) {
      foundTags.add(m[1]);
    }
    tags = [...foundTags];
  }

  if (!name) {
    const firstLine = body.split('\n')[0]?.replace(/^#+\s*/, '').trim() ?? '';
    name = firstLine.length > 64 ? `${firstLine.slice(0, 61)}…` : firstLine || item.id;
  }

  const reuseCount = Math.max(0, item.reuseCount);
  const successCount = Math.max(0, item.successCount);
  const successRate = reuseCount > 0 ? Math.min(1, successCount / reuseCount) : 0;

  return {
    id: item.id,
    projectId: item.projectId,
    kind,
    name,
    description,
    body,
    tags,
    variables,
    version,
    stars,
    reuseCount,
    successCount,
    successRate
  };
}

/** Parse a hub setting JSON boolean (e.g. `privacy.active_time.enabled`), defaulting to `fallback`. */
export function parseBoolSetting(valueJson: string | null | undefined, fallback: boolean): boolean {
  if (!valueJson || !valueJson.trim()) return fallback;
  try {
    const parsed = JSON.parse(valueJson);
    if (typeof parsed === 'boolean') return parsed;
  } catch {
    const low = valueJson.trim().toLowerCase();
    if (low === 'true') return true;
    if (low === 'false') return false;
  }
  return fallback;
}
