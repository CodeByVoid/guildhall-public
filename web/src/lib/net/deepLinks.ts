// P21 Feishu touchpoints & deep-link parser/router for H5 and web (Dev Plan §11.1, §13, §22 WP-162;
// Master Plan Part 20 C27, C32, C34).
//
// Zero-proto, lightweight module safe to import from root `+layout.svelte` without inflating
// the 200 KiB gzipped shell bundle budget.
//
// Parses:
//   - Tailnet / relative `/app/...` and `/...` URLs from Feishu H5 cards and browsers
//   - Custom-scheme `guildhall://...` URLs (C27 DeepLink parity)
//   - Query-style Feishu card links (`/?thread=<id>&seq=<n>`, `/app/?deeplink=...`)
// Preserves pending deep-link targets across P01 Sign-in and the V6 Privacy Notice Gate (R38)
// using non-secret `sessionStorage` (Dev Plan §11.5: no secrets in localStorage).

export type AdminHubTab = 'health' | 'queue' | 'storage' | 'walls' | 'diagnostics';
export type AdminPeopleTab =
  | 'members'
  | 'roles'
  | 'onduty'
  | 'handovers'
  | 'policies'
  | 'providers'
  | 'signing'
  | 'budgets';

export type DeepLinkTarget =
  | { readonly kind: 'home' }
  | { readonly kind: 'thread'; readonly threadId: string; readonly seq: number | null }
  | { readonly kind: 'new_thread'; readonly projectId: string | null }
  | { readonly kind: 'run'; readonly runId: string }
  | { readonly kind: 'runs' }
  | { readonly kind: 'build'; readonly jobId: string | null }
  | { readonly kind: 'projects' }
  | { readonly kind: 'project'; readonly projectId: string }
  | { readonly kind: 'project_board'; readonly projectId: string; readonly cardId: string | null }
  | { readonly kind: 'project_archive'; readonly projectId: string }
  | { readonly kind: 'archive'; readonly projectId: string | null }
  | { readonly kind: 'backlog'; readonly itemId: string }
  | { readonly kind: 'inbox'; readonly tab: string | null }
  | { readonly kind: 'brief'; readonly date: string | null }
  | { readonly kind: 'daily_log'; readonly date: string | null }
  | { readonly kind: 'analytics'; readonly date: string | null }
  | {
      readonly kind: 'team';
      readonly date: string | null;
      readonly person: string | null;
      readonly project: string | null;
    }
  | { readonly kind: 'ledger'; readonly tab: 'mine' | 'team' | null }
  | { readonly kind: 'automations' }
  | { readonly kind: 'automation'; readonly automationId: string }
  | { readonly kind: 'library'; readonly query: string | null }
  | { readonly kind: 'notifications' }
  | { readonly kind: 'search'; readonly query: string | null }
  | { readonly kind: 'settings'; readonly section: 'privacy' | 'signing' | null }
  | { readonly kind: 'admin_hub'; readonly tab: AdminHubTab; readonly alertId: string | null }
  | { readonly kind: 'admin_people'; readonly tab: AdminPeopleTab }
  | { readonly kind: 'admin_audit'; readonly actor: string | null; readonly action: string | null }
  | { readonly kind: 'setup' };

export interface ParsedDeepLink {
  readonly target: DeepLinkTarget;
  /** Canonical app-relative path + query (without base prefix), e.g. `/threads/thr_1?seq=42`. */
  readonly routePath: string;
  /** Full href prefixed with `basePath` (e.g. `/app/threads/thr_1?seq=42`). */
  readonly href: string;
  /** Equivalent desktop custom-scheme URL (`guildhall://...`) for "Continue in the desktop app". */
  readonly desktopUrl: string;
  /** True when input resolved to a known Guild Hall target; false when defaulted to Home. */
  readonly matched: boolean;
}

export type StorageLike = Pick<Storage, 'getItem' | 'setItem' | 'removeItem'>;

export const PENDING_DEEP_LINK_KEY = 'guildhall.web.pending_deep_link';
export const PENDING_REAUTH_RETURN_KEY = 'guildhall.web.pending_reauth_return';

const VALID_HUB_TABS = new Set<AdminHubTab>(['health', 'queue', 'storage', 'walls', 'diagnostics']);
const VALID_PEOPLE_TABS = new Set<AdminPeopleTab>([
  'members',
  'roles',
  'onduty',
  'handovers',
  'policies',
  'providers',
  'signing',
  'budgets'
]);

const PUBLIC_AUTH_PREFIXES = ['/signin', '/auth/callback', '/auth/reauth'];

function normalizeBasePath(basePath?: string): string {
  if (!basePath) return '';
  const trimmed = basePath.trim().replace(/\/+$/, '');
  if (!trimmed || trimmed === '/') return '';
  return trimmed.startsWith('/') ? trimmed : `/${trimmed}`;
}

/** Combine an optional base path (e.g. `/app`) with a canonical app-relative routePath. */
export function toAppHref(routePath: string, basePath?: string): string {
  const base = normalizeBasePath(basePath);
  const clean = routePath.startsWith('/') ? routePath : `/${routePath}`;
  if (!base) return clean;
  if (clean === '/') return `${base}/`;
  return `${base}${clean}`;
}

function parsePositiveInt(raw: string | null): number | null {
  if (!raw) return null;
  const trimmed = raw.trim();
  if (!/^\d+$/.test(trimmed)) return null;
  const n = Number(trimmed);
  return Number.isSafeInteger(n) && n > 0 ? n : null;
}

function safeDecode(seg: string): string {
  try {
    return decodeURIComponent(seg);
  } catch {
    return seg;
  }
}

function isSafeId(id: string): boolean {
  return id.length > 0 && id.length <= 128 && !id.includes('/') && !id.includes('..') && !id.includes('\\');
}

function parseHubTab(raw: string | null): AdminHubTab {
  if (raw && VALID_HUB_TABS.has(raw as AdminHubTab)) {
    return raw as AdminHubTab;
  }
  return 'health';
}

function parsePeopleTab(raw: string | null): AdminPeopleTab {
  if (raw && VALID_PEOPLE_TABS.has(raw as AdminPeopleTab)) {
    return raw as AdminPeopleTab;
  }
  return 'members';
}

function buildResult(
  target: DeepLinkTarget,
  routePath: string,
  desktopUrl: string,
  matched: boolean,
  basePath?: string
): ParsedDeepLink {
  return {
    target,
    routePath,
    href: toAppHref(routePath, basePath),
    desktopUrl,
    matched
  };
}

function stripAppMountPrefix(pathname: string, basePath?: string): string {
  let path = pathname || '/';
  const base = normalizeBasePath(basePath);
  if (base && (path === base || path.startsWith(`${base}/`))) {
    path = path.slice(base.length) || '/';
  } else if (path === '/app' || path.startsWith('/app/')) {
    path = path.slice('/app'.length) || '/';
  }
  if (!path.startsWith('/')) {
    path = `/${path}`;
  }
  return path;
}

function extractPathAndQuery(rawInput: string, basePath?: string): { segments: string[]; params: URLSearchParams } | null {
  const trimmed = rawInput.trim();
  if (!trimmed) return null;

  // Reject dangerous or non-guildhall non-http schemes outright.
  const schemeMatch = trimmed.match(/^([a-zA-Z][a-zA-Z0-9+.-]*):/);
  if (schemeMatch) {
    const scheme = schemeMatch[1].toLowerCase();
    if (scheme !== 'http' && scheme !== 'https' && scheme !== 'guildhall') {
      return null;
    }
  }

  let pathname = '/';
  let params: URLSearchParams;

  if (/^guildhall:\/\//i.test(trimmed)) {
    // Custom scheme: `guildhall://thread/thr_1?seq=42` -> host="thread", pathname="/thr_1"
    let parsed: URL;
    try {
      parsed = new URL(trimmed);
    } catch {
      return null;
    }
    const hostPart = parsed.host ? `/${parsed.host}` : '';
    pathname = `${hostPart}${parsed.pathname || ''}`;
    params = parsed.searchParams;
  } else if (/^https?:\/\//i.test(trimmed)) {
    let parsed: URL;
    try {
      parsed = new URL(trimmed);
    } catch {
      return null;
    }
    pathname = stripAppMountPrefix(parsed.pathname, basePath);
    params = parsed.searchParams;
  } else {
    let parsed: URL;
    try {
      parsed = new URL(trimmed.startsWith('/') || trimmed.startsWith('?') ? trimmed : `/${trimmed}`, 'https://guildhall.local');
    } catch {
      return null;
    }
    pathname = stripAppMountPrefix(parsed.pathname, basePath);
    params = parsed.searchParams;
  }

  const rawSegments = pathname
    .split('/')
    .filter((s) => s.length > 0)
    .map(safeDecode);

  if (rawSegments.some((s) => s === '..' || s === '.' || s.includes('\\'))) {
    return null;
  }

  return { segments: rawSegments, params };
}

/**
 * Parse any Guild Hall deep link (`guildhall://...`, `/app/...`, relative `/...`, or full Feishu card URL)
 * into a canonical H5 route and typed target. Unknown or unsafe inputs safely fall back to Home (`/`).
 */
export function parseDeepLink(input: string, basePath?: string): ParsedDeepLink {
  const home = buildResult({ kind: 'home' }, '/', 'guildhall://home', false, basePath);
  const extracted = extractPathAndQuery(input, basePath);
  if (!extracted) return home;

  const { segments, params } = extracted;

  // Support wrapped `?deeplink=...` parameter (e.g. Feishu redirect wrappers).
  const wrapped = params.get('deeplink');
  if (wrapped && segments.length === 0) {
    return parseDeepLink(wrapped, basePath);
  }

  // Support query-form thread deep links: `/app/?thread=thr_1&seq=42` or `/?thread=thr_1&seq=42`.
  if (segments.length === 0) {
    const qThread = params.get('thread');
    if (qThread && isSafeId(qThread)) {
      const seq = parsePositiveInt(params.get('seq'));
      const qs = seq ? `?seq=${seq}` : '';
      return buildResult(
        { kind: 'thread', threadId: qThread, seq },
        `/threads/${encodeURIComponent(qThread)}${qs}`,
        `guildhall://thread/${encodeURIComponent(qThread)}${qs}`,
        true,
        basePath
      );
    }
    const qAlert = params.get('alert');
    if (qAlert && isSafeId(qAlert)) {
      return buildResult(
        { kind: 'admin_hub', tab: 'health', alertId: qAlert },
        `/admin/hub?tab=health&alert=${encodeURIComponent(qAlert)}`,
        `guildhall://alert/${encodeURIComponent(qAlert)}`,
        true,
        basePath
      );
    }
    const qBrief = params.get('brief');
    if (qBrief && /^\d{4}-\d{2}-\d{2}$/.test(qBrief)) {
      return buildResult(
        { kind: 'brief', date: qBrief },
        `/brief/${qBrief}`,
        `guildhall://brief/${qBrief}`,
        true,
        basePath
      );
    }
    return buildResult({ kind: 'home' }, '/', 'guildhall://home', true, basePath);
  }

  const head = segments[0].toLowerCase();
  const second = segments[1] ?? '';
  const third = segments[2]?.toLowerCase() ?? '';

  // P05 Thread (`threads/<id>?seq=<n>` or `thread/<id>?seq=<n>`) & P06 New thread
  if (head === 'threads' || head === 'thread') {
    if (second === 'new') {
      const projectId = params.get('project');
      const qs = projectId && isSafeId(projectId) ? `?project=${encodeURIComponent(projectId)}` : '';
      return buildResult(
        { kind: 'new_thread', projectId: projectId && isSafeId(projectId) ? projectId : null },
        `/threads/new${qs}`,
        `guildhall://threads/new${qs}`,
        true,
        basePath
      );
    }
    if (isSafeId(second)) {
      const seq = parsePositiveInt(params.get('seq'));
      const qs = seq ? `?seq=${seq}` : '';
      return buildResult(
        { kind: 'thread', threadId: second, seq },
        `/threads/${encodeURIComponent(second)}${qs}`,
        `guildhall://thread/${encodeURIComponent(second)}${qs}`,
        true,
        basePath
      );
    }
    return home;
  }

  // P07 Run detail & P12 Runs history (`runs/<id>`, `run/<id>`, `runs`)
  if (head === 'runs' || head === 'run') {
    if (isSafeId(second)) {
      return buildResult(
        { kind: 'run', runId: second },
        `/runs/${encodeURIComponent(second)}`,
        `guildhall://run/${encodeURIComponent(second)}`,
        true,
        basePath
      );
    }
    return buildResult({ kind: 'runs' }, '/runs', 'guildhall://runs', true, basePath);
  }

  // P08 Build workspace (`builds`, `builds/<id>`, `build/<id>`, `job/<id>`, `jobs/<id>`)
  if (head === 'builds' || head === 'build' || head === 'job' || head === 'jobs') {
    if (isSafeId(second)) {
      return buildResult(
        { kind: 'build', jobId: second },
        `/builds/${encodeURIComponent(second)}`,
        `guildhall://job/${encodeURIComponent(second)}`,
        true,
        basePath
      );
    }
    return buildResult({ kind: 'build', jobId: null }, '/builds', 'guildhall://builds', true, basePath);
  }

  // P03 Projects, P04 Project overview, P22 Project board
  if (head === 'projects' || head === 'project') {
    if (!second) {
      return buildResult({ kind: 'projects' }, '/projects', 'guildhall://projects', true, basePath);
    }
    if (!isSafeId(second)) return home;
    if (third === 'board') {
      const cardId = params.get('card');
      const safeCard = cardId && isSafeId(cardId) ? cardId : null;
      const qs = safeCard ? `?card=${encodeURIComponent(safeCard)}` : '';
      return buildResult(
        { kind: 'project_board', projectId: second, cardId: safeCard },
        `/projects/${encodeURIComponent(second)}/board${qs}`,
        `guildhall://project/${encodeURIComponent(second)}/board${qs}`,
        true,
        basePath
      );
    }
    if (third === 'archive') {
      return buildResult(
        { kind: 'project_archive', projectId: second },
        `/projects/${encodeURIComponent(second)}/archive`,
        `guildhall://project/${encodeURIComponent(second)}/archive`,
        true,
        basePath
      );
    }
    return buildResult(
      { kind: 'project', projectId: second },
      `/projects/${encodeURIComponent(second)}`,
      `guildhall://project/${encodeURIComponent(second)}`,
      true,
      basePath
    );
  }

  // P29 Backlog item (`backlog/<id>`, `item/<id>`)
  if (head === 'backlog' || head === 'item') {
    if (isSafeId(second)) {
      return buildResult(
        { kind: 'backlog', itemId: second },
        `/backlog/${encodeURIComponent(second)}`,
        `guildhall://item/${encodeURIComponent(second)}`,
        true,
        basePath
      );
    }
    return home;
  }

  // P18 Alert deep link (`alert/<id>`, `alerts/<id>`)
  if (head === 'alert' || head === 'alerts') {
    if (isSafeId(second)) {
      return buildResult(
        { kind: 'admin_hub', tab: 'health', alertId: second },
        `/admin/hub?tab=health&alert=${encodeURIComponent(second)}`,
        `guildhall://alert/${encodeURIComponent(second)}`,
        true,
        basePath
      );
    }
    return buildResult(
      { kind: 'admin_hub', tab: 'health', alertId: null },
      '/admin/hub?tab=health',
      'guildhall://admin/hub?tab=health',
      true,
      basePath
    );
  }

  // P18, P19, P20 Admin routes (`admin/hub`, `admin/alerts/<id>`, `admin/nodes`, `admin/people`, `admin/signing`, `admin/audit`)
  if (head === 'admin') {
    const sub = second.toLowerCase();
    if (!sub || sub === 'hub') {
      const alertRaw = params.get('alert');
      const alertId = alertRaw && isSafeId(alertRaw) ? alertRaw : null;
      const tab = alertId ? 'health' : parseHubTab(params.get('tab'));
      const qs = new URLSearchParams({ tab });
      if (alertId) qs.set('alert', alertId);
      const desktop = alertId
        ? `guildhall://alert/${encodeURIComponent(alertId)}`
        : `guildhall://admin/hub?tab=${tab}`;
      return buildResult(
        { kind: 'admin_hub', tab, alertId },
        `/admin/hub?${qs.toString()}`,
        desktop,
        true,
        basePath
      );
    }
    if (sub === 'alerts') {
      const alertId = isSafeId(segments[2] ?? '') ? segments[2] : null;
      const qs = new URLSearchParams({ tab: 'health' });
      if (alertId) qs.set('alert', alertId);
      return buildResult(
        { kind: 'admin_hub', tab: 'health', alertId },
        `/admin/hub?${qs.toString()}`,
        alertId ? `guildhall://alert/${encodeURIComponent(alertId)}` : 'guildhall://admin/hub?tab=health',
        true,
        basePath
      );
    }
    if (sub === 'nodes') {
      return buildResult(
        { kind: 'admin_hub', tab: 'queue', alertId: null },
        '/admin/hub?tab=queue',
        'guildhall://admin/nodes',
        true,
        basePath
      );
    }
    if (sub === 'people') {
      const tab = parsePeopleTab(params.get('tab'));
      return buildResult(
        { kind: 'admin_people', tab },
        `/admin/people?tab=${tab}`,
        `guildhall://admin/people?tab=${tab}`,
        true,
        basePath
      );
    }
    if (sub === 'signing' || (sub === 'p19' && third === 'signing')) {
      return buildResult(
        { kind: 'admin_people', tab: 'signing' },
        '/admin/people?tab=signing',
        'guildhall://admin/signing',
        true,
        basePath
      );
    }
    if (sub === 'audit') {
      const actor = params.get('actor') || null;
      const action = params.get('action') || null;
      const qs = new URLSearchParams();
      if (actor) qs.set('actor', actor);
      if (action) qs.set('action', action);
      const suffix = qs.toString() ? `?${qs.toString()}` : '';
      return buildResult(
        { kind: 'admin_audit', actor, action },
        `/admin/audit${suffix}`,
        `guildhall://admin/audit${suffix}`,
        true,
        basePath
      );
    }
    return home;
  }

  // P28 First-run setup (desktop-only message + read-only progress)
  if (head === 'setup') {
    return buildResult({ kind: 'setup' }, '/setup', 'guildhall://setup', true, basePath);
  }

  // P09 Inbox
  if (head === 'inbox') {
    const tab = params.get('tab') || null;
    const qs = tab ? `?tab=${encodeURIComponent(tab)}` : '';
    return buildResult({ kind: 'inbox', tab }, `/inbox${qs}`, `guildhall://inbox${qs}`, true, basePath);
  }

  // P23 Morning brief (`brief`, `brief/<date>`, Feishu brief card target `app/brief/<date>`)
  if (head === 'brief') {
    const date = isSafeId(second) ? second : params.get('date');
    const safeDate = date && /^\d{4}-\d{2}-\d{2}$/.test(date) ? date : null;
    return buildResult(
      { kind: 'brief', date: safeDate },
      safeDate ? `/brief/${safeDate}` : '/brief',
      safeDate ? `guildhall://brief/${safeDate}` : 'guildhall://brief',
      true,
      basePath
    );
  }

  // P25 Daily log & daily updates (`daily-log`, `daily`)
  if (head === 'daily-log' || head === 'daily') {
    const date = isSafeId(second) ? second : params.get('date');
    const safeDate = date && /^\d{4}-\d{2}-\d{2}$/.test(date) ? date : null;
    const qs = safeDate ? `?date=${safeDate}` : '';
    return buildResult(
      { kind: 'daily_log', date: safeDate },
      `/daily-log${qs}`,
      `guildhall://daily-log${qs}`,
      true,
      basePath
    );
  }

  // P14 Project & Org Analytics (`analytics`)
  if (head === 'analytics') {
    const date = params.get('date');
    const safeDate = date && /^\d{4}-\d{2}-\d{2}$/.test(date) ? date : null;
    const qs = safeDate ? `?date=${safeDate}` : '';
    return buildResult(
      { kind: 'analytics', date: safeDate },
      `/analytics${qs}`,
      `guildhall://analytics${qs}`,
      true,
      basePath
    );
  }

  // P15 Team dashboard & drill-down (`team`, `team/drilldown`)
  if (head === 'team') {
    const date = params.get('date');
    const safeDate = date && /^\d{4}-\d{2}-\d{2}$/.test(date) ? date : null;
    const personRaw = params.get('person');
    const person = personRaw && isSafeId(personRaw) ? personRaw : null;
    const projectRaw = params.get('project');
    const project = projectRaw && isSafeId(projectRaw) ? projectRaw : null;
    const qs = new URLSearchParams();
    if (safeDate) qs.set('date', safeDate);
    if (person) qs.set('person', person);
    if (project) qs.set('project', project);
    const suffix = qs.toString() ? `?${qs.toString()}` : '';
    return buildResult(
      { kind: 'team', date: safeDate, person, project },
      `/team${suffix}`,
      `guildhall://team${suffix}`,
      true,
      basePath
    );
  }

  // P24 Usage & activity ledger (`ledger`)
  if (head === 'ledger') {
    const rawTab = params.get('tab');
    const tab = rawTab === 'team' || rawTab === 'mine' ? rawTab : null;
    const qs = tab ? `?tab=${tab}` : '';
    return buildResult(
      { kind: 'ledger', tab },
      `/ledger${qs}`,
      `guildhall://ledger${qs}`,
      true,
      basePath
    );
  }

  // P10 Automations & P11 Automation builder (`automations`, `automations/<id>`, `automation/<id>`)
  if (head === 'automations' || head === 'automation') {
    if (isSafeId(second)) {
      return buildResult(
        { kind: 'automation', automationId: second },
        `/automations/${encodeURIComponent(second)}`,
        `guildhall://automations/${encodeURIComponent(second)}`,
        true,
        basePath
      );
    }
    return buildResult(
      { kind: 'automations' },
      '/automations',
      'guildhall://automations',
      true,
      basePath
    );
  }

  // P13 Library (`library`)
  if (head === 'library') {
    const q = params.get('q') || null;
    const qs = q ? `?q=${encodeURIComponent(q)}` : '';
    return buildResult(
      { kind: 'library', query: q },
      `/library${qs}`,
      `guildhall://library${qs}`,
      true,
      basePath
    );
  }

  // P26 Stage archive (`archive`, `archive/<projectId>`)
  if (head === 'archive') {
    if (isSafeId(second)) {
      return buildResult(
        { kind: 'project_archive', projectId: second },
        `/projects/${encodeURIComponent(second)}/archive`,
        `guildhall://project/${encodeURIComponent(second)}/archive`,
        true,
        basePath
      );
    }
    const proj = params.get('project');
    const safeProj = proj && isSafeId(proj) ? proj : null;
    const qs = safeProj ? `?project=${encodeURIComponent(safeProj)}` : '';
    return buildResult(
      { kind: 'archive', projectId: safeProj },
      `/archive${qs}`,
      `guildhall://archive${qs}`,
      true,
      basePath
    );
  }

  // P30 Notifications
  if (head === 'notifications') {
    return buildResult({ kind: 'notifications' }, '/notifications', 'guildhall://notifications', true, basePath);
  }

  // P16 Search
  if (head === 'search') {
    const q = params.get('q') || null;
    const qs = q ? `?q=${encodeURIComponent(q)}` : '';
    return buildResult({ kind: 'search', query: q }, `/search${qs}`, `guildhall://search${qs}`, true, basePath);
  }

  // P17 Settings & privacy routes (`settings`, `settings/privacy`, `settings/signing`, `privacy`)
  if (head === 'settings') {
    const sub = second.toLowerCase();
    const section = sub === 'privacy' || sub === 'signing' ? sub : null;
    const qs = section ? `?section=${section}` : '';
    return buildResult(
      { kind: 'settings', section },
      `/settings${qs}`,
      section ? `guildhall://settings/${section}` : 'guildhall://settings',
      true,
      basePath
    );
  }

  if (head === 'privacy') {
    return buildResult(
      { kind: 'settings', section: 'privacy' },
      '/settings?section=privacy',
      'guildhall://privacy',
      true,
      basePath
    );
  }

  if (head === 'home') {
    return buildResult({ kind: 'home' }, '/', 'guildhall://home', true, basePath);
  }

  return home;
}

/** Validate that a stored return path is strictly an internal relative path (never open-redirect). */
export function sanitizeAppReturnPath(raw: string | null | undefined, basePath?: string): string | null {
  if (!raw) return null;
  const trimmed = raw.trim();
  if (!trimmed || trimmed.startsWith('//') || /^[a-zA-Z][a-zA-Z0-9+.-]*:/.test(trimmed)) {
    return null;
  }
  const parsed = parseDeepLink(trimmed, basePath);
  if (!parsed.matched) return null;
  if (PUBLIC_AUTH_PREFIXES.some((p) => parsed.routePath === p || parsed.routePath.startsWith(`${p}?`))) {
    return null;
  }
  return parsed.routePath;
}

function defaultSessionStorage(): StorageLike | null {
  if (typeof sessionStorage !== 'undefined') return sessionStorage;
  return null;
}

/**
 * Persist a deep-link target before redirecting an unauthenticated user to P01 Sign-in
 * so tapping a Feishu card link lands on the exact target right after sign-in and privacy gate.
 */
export function savePendingDeepLink(
  input: string,
  options?: { basePath?: string; storage?: StorageLike | null }
): string | null {
  const parsed = parseDeepLink(input, options?.basePath);
  if (!parsed.matched) return null;
  if (parsed.routePath === '/') return null;
  if (PUBLIC_AUTH_PREFIXES.some((p) => parsed.routePath === p || parsed.routePath.startsWith(`${p}?`))) {
    return null;
  }
  const store = options?.storage !== undefined ? options.storage : defaultSessionStorage();
  try {
    store?.setItem(PENDING_DEEP_LINK_KEY, parsed.routePath);
  } catch {
    // Ignore restricted storage errors.
  }
  return parsed.routePath;
}

export function peekPendingDeepLink(storage?: StorageLike | null): string | null {
  const store = storage !== undefined ? storage : defaultSessionStorage();
  if (!store) return null;
  try {
    return sanitizeAppReturnPath(store.getItem(PENDING_DEEP_LINK_KEY));
  } catch {
    return null;
  }
}

export function consumePendingDeepLink(storage?: StorageLike | null): string | null {
  const store = storage !== undefined ? storage : defaultSessionStorage();
  if (!store) return null;
  try {
    const val = sanitizeAppReturnPath(store.getItem(PENDING_DEEP_LINK_KEY));
    store.removeItem(PENDING_DEEP_LINK_KEY);
    return val;
  } catch {
    return null;
  }
}

export function clearPendingDeepLink(storage?: StorageLike | null): void {
  const store = storage !== undefined ? storage : defaultSessionStorage();
  try {
    store?.removeItem(PENDING_DEEP_LINK_KEY);
  } catch {
    // Ignore storage errors.
  }
}

/** Save a return route before redirecting to `/auth/reauth` for H5 emergency actions (R36). */
export function savePendingReauthReturn(
  routePath: string,
  options?: { basePath?: string; storage?: StorageLike | null }
): string | null {
  const clean = sanitizeAppReturnPath(routePath, options?.basePath);
  if (!clean) return null;
  const store = options?.storage !== undefined ? options.storage : defaultSessionStorage();
  try {
    store?.setItem(PENDING_REAUTH_RETURN_KEY, clean);
  } catch {
    // Ignore restricted storage errors.
  }
  return clean;
}

export function consumePendingReauthReturn(storage?: StorageLike | null): string | null {
  const store = storage !== undefined ? storage : defaultSessionStorage();
  if (!store) return null;
  try {
    const val = sanitizeAppReturnPath(store.getItem(PENDING_REAUTH_RETURN_KEY));
    store.removeItem(PENDING_REAUTH_RETURN_KEY);
    return val;
  } catch {
    return null;
  }
}

/**
 * Resolve the exact href to navigate to once authentication AND V6 privacy gate have succeeded.
 * Consumes any pending deep link first, otherwise returns `fallbackRoute` (default `/`).
 */
export function resolvePostAuthHref(options?: {
  basePath?: string;
  fallbackRoute?: string;
  storage?: StorageLike | null;
}): string {
  const pending = consumePendingDeepLink(options?.storage);
  const routePath = pending ?? options?.fallbackRoute ?? '/';
  return toAppHref(routePath, options?.basePath);
}
