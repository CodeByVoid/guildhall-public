// Deterministic TV Wall layout engine (WP-311, Dev Plan §12.3, §12.4, §12.8; Master Plan C33).
//
// Guarantees:
//   - Deterministic coordinates from project & thread IDs so positions survive restarts & resyncs.
//   - Supports up to 8 projects & 40 active shared threads cleanly on 16:9 TV viewports
//     (1920x1080, 3840x2160) as well as desktop browser windows.
//   - Zero overlapping project cards, zero overlapping thread nodes, and zero overlapping regions.
//   - Bounded allocations & fixed capacity limits for flat <= 300 MB memory over 8+ hours.

import type { WallProjectState } from '$lib/state/reducers';
import {
  resolveProjectStageIndex,
  WALL_MAX_PROJECTS,
  WALL_MAX_THREADS,
  type WallEffectiveMode,
  type WallThreadRenderInput
} from './types';

export interface WallRect {
  readonly x: number;
  readonly y: number;
  readonly width: number;
  readonly height: number;
}

export interface WallProjectLayout {
  readonly project: WallProjectState;
  readonly rect: WallRect;
  readonly headerRect: WallRect;
  readonly orbitCenterX: number;
  readonly orbitCenterY: number;
  readonly orbitRadius: number;
  readonly stageIndex: number;
  readonly colorIndex: number;
  readonly active: boolean;
  readonly threadIds: readonly string[];
}

export interface WallThreadLayout {
  readonly thread: WallThreadRenderInput;
  readonly projectId: string;
  readonly x: number;
  readonly y: number;
  readonly radius: number;
  readonly orbitCenterX: number;
  readonly orbitCenterY: number;
  readonly orbitRadius: number;
  readonly orbitAngleRad: number;
  readonly ringIndex: number;
  readonly colorIndex: number;
  readonly stepIndex: number;
  readonly stepTotal: number;
  readonly waiting: boolean;
  readonly redLine: boolean;
}

export interface WallLayoutResult {
  readonly width: number;
  readonly height: number;
  readonly scale: number;
  readonly mode: WallEffectiveMode;
  readonly headerRect: WallRect;
  readonly footerRect: WallRect;
  readonly mapRect: WallRect;
  readonly sidePanelRect: WallRect;
  readonly projectsPanelRect: WallRect;
  readonly livePanelRect: WallRect;
  readonly ambientSummaryRect: WallRect;
  readonly ambientScheduleRect: WallRect;
  readonly projects: readonly WallProjectLayout[];
  readonly threads: readonly WallThreadLayout[];
}

/** Deterministic 32-bit FNV-1a hash for stable ID-to-slot and accent assignment across restarts. */
export function hashWallId(id: string): number {
  let h = 0x811c9dc5;
  for (let i = 0; i < id.length; i++) {
    h ^= id.charCodeAt(i);
    h = Math.imul(h, 0x01000193);
  }
  return h >>> 0;
}

/** Check whether two axis-aligned rectangles overlap with positive area (touching edges do not overlap). */
export function rectsOverlap(a: WallRect, b: WallRect): boolean {
  return (
    a.x < b.x + b.width &&
    a.x + a.width > b.x &&
    a.y < b.y + b.height &&
    a.y + a.height > b.y
  );
}

/** Check whether two circles strictly overlap (touching edges do not overlap). */
export function circlesOverlap(
  ax: number,
  ay: number,
  ar: number,
  bx: number,
  by: number,
  br: number
): boolean {
  const dx = ax - bx;
  const dy = ay - by;
  const minDist = ar + br;
  return dx * dx + dy * dy < minDist * minDist - 1e-6;
}

function chooseProjectGrid(count: number, mapAspect: number): { cols: number; rows: number } {
  if (count <= 1) return { cols: 1, rows: 1 };
  if (count === 2) return mapAspect >= 1.1 ? { cols: 2, rows: 1 } : { cols: 1, rows: 2 };
  if (count <= 4) return { cols: 2, rows: 2 };
  if (count <= 6) return { cols: 3, rows: 2 };
  return { cols: 4, rows: 2 };
}

function compareStableId(a: string, b: string): number {
  if (a < b) return -1;
  if (a > b) return 1;
  return 0;
}

function inferStepProgress(t: WallThreadRenderInput): { stepIndex: number; stepTotal: number } {
  if (
    typeof t.step_index === 'number' &&
    typeof t.step_total === 'number' &&
    t.step_total > 0
  ) {
    return {
      stepIndex: Math.max(1, Math.min(t.step_total, Math.round(t.step_index))),
      stepTotal: Math.max(1, Math.min(8, Math.round(t.step_total)))
    };
  }
  const st = t.status.toLowerCase();
  if (st === 'done' || st === 'closed' || st === 'archived') {
    return { stepIndex: 5, stepTotal: 5 };
  }
  if (st === 'waiting' || st === 'needs_input' || st === 'red_line') {
    return { stepIndex: 3, stepTotal: 5 };
  }
  if (st === 'running' || st === 'active') {
    return { stepIndex: 2 + (hashWallId(t.thread_id) % 3), stepTotal: 5 };
  }
  return { stepIndex: 1, stepTotal: 5 };
}

function isWaitingThread(t: WallThreadRenderInput): boolean {
  const st = t.status.toLowerCase();
  return (
    t.waiting_kind === 'person' ||
    t.waiting_kind === 'red_line' ||
    t.waiting_kind === 'build' ||
    t.waiting_kind === 'heavy_window' ||
    st === 'waiting' ||
    st === 'needs_input' ||
    st === 'waiting_input' ||
    st === 'interrupted'
  );
}

function isRedLineThread(t: WallThreadRenderInput): boolean {
  const st = t.status.toLowerCase();
  return t.waiting_kind === 'red_line' || st === 'red_line' || st === 'approval_waiting';
}

/**
 * Compute deterministic, non-overlapping layout for the entire TV wall viewport.
 * Pure function with zero side effects and bounded O(P + T) output (P <= 8, T <= 40).
 */
export function computeWallLayout(params: {
  readonly width: number;
  readonly height: number;
  readonly mode: WallEffectiveMode;
  readonly projects: readonly WallProjectState[];
  readonly threads: readonly WallThreadRenderInput[];
}): WallLayoutResult {
  const width = Math.max(640, Math.round(params.width));
  const height = Math.max(360, Math.round(params.height));
  const scale = Math.min(width / 1920, height / 1080);

  const outerPad = Math.max(12, Math.round(24 * scale));
  const gap = Math.max(10, Math.round(18 * scale));
  const headerH = Math.max(52, Math.round(height * 0.082));
  const footerH = Math.max(64, Math.round(height * 0.105));

  const headerRect: WallRect = {
    x: outerPad,
    y: outerPad,
    width: width - outerPad * 2,
    height: headerH
  };

  const footerRect: WallRect = {
    x: outerPad,
    y: height - outerPad - footerH,
    width: width - outerPad * 2,
    height: footerH
  };

  const bodyY = headerRect.y + headerRect.height + gap;
  const bodyH = Math.max(180, footerRect.y - gap - bodyY);
  const bodyW = width - outerPad * 2;

  const mapW = Math.floor((bodyW - gap) * 0.65);
  const sideW = bodyW - gap - mapW;

  const mapRect: WallRect = {
    x: outerPad,
    y: bodyY,
    width: mapW,
    height: bodyH
  };

  const sidePanelRect: WallRect = {
    x: mapRect.x + mapRect.width + gap,
    y: bodyY,
    width: sideW,
    height: bodyH
  };

  const projectsPanelH = Math.floor((bodyH - gap) * 0.42);
  const projectsPanelRect: WallRect = {
    x: sidePanelRect.x,
    y: sidePanelRect.y,
    width: sidePanelRect.width,
    height: projectsPanelH
  };

  const livePanelRect: WallRect = {
    x: sidePanelRect.x,
    y: projectsPanelRect.y + projectsPanelRect.height + gap,
    width: sidePanelRect.width,
    height: bodyH - projectsPanelH - gap
  };

  const ambientHalfW = Math.floor((bodyW - gap) * 0.5);
  const ambientSummaryRect: WallRect = {
    x: outerPad,
    y: bodyY,
    width: ambientHalfW,
    height: bodyH
  };

  const ambientScheduleRect: WallRect = {
    x: outerPad + ambientHalfW + gap,
    y: bodyY,
    width: bodyW - ambientHalfW - gap,
    height: bodyH
  };

  // Cap & deterministically sort projects by project_id so positions survive restarts & resyncs.
  const sortedProjects = [...params.projects]
    .sort((a, b) => compareStableId(a.project_id, b.project_id))
    .slice(0, WALL_MAX_PROJECTS);

  // If threads reference a project not listed in `projects`, synthesize a fallback project zone
  // up to WALL_MAX_PROJECTS so no shared thread is dropped invisibly.
  const knownProjectIds = new Set(sortedProjects.map((p) => p.project_id));
  const cappedThreads = [...params.threads]
    .sort((a, b) => compareStableId(a.thread_id, b.thread_id))
    .slice(0, WALL_MAX_THREADS);

  for (const t of cappedThreads) {
    if (sortedProjects.length >= WALL_MAX_PROJECTS) break;
    if (t.project_id && !knownProjectIds.has(t.project_id)) {
      knownProjectIds.add(t.project_id);
      sortedProjects.push({
        project_id: t.project_id,
        name: t.project_id,
        stage: 'development',
        open_threads: 1,
        running_turns: t.status.toLowerCase() === 'running' ? 1 : 0
      });
    }
  }
  sortedProjects.sort((a, b) => compareStableId(a.project_id, b.project_id));

  // Group threads deterministically by project_id.
  const threadsByProject = new Map<string, WallThreadRenderInput[]>();
  const orphanThreads: WallThreadRenderInput[] = [];
  for (const p of sortedProjects) {
    threadsByProject.set(p.project_id, []);
  }
  for (const t of cappedThreads) {
    const bucket = threadsByProject.get(t.project_id);
    if (bucket) {
      bucket.push(t);
    } else if (sortedProjects.length > 0) {
      // Deterministically map overflow project thread into a stable project cell.
      const idx = hashWallId(t.project_id || t.thread_id) % sortedProjects.length;
      threadsByProject.get(sortedProjects[idx].project_id)!.push(t);
    } else {
      orphanThreads.push(t);
    }
  }

  const projectLayouts: WallProjectLayout[] = [];
  const threadLayouts: WallThreadLayout[] = [];

  if (sortedProjects.length > 0) {
    const { cols, rows } = chooseProjectGrid(
      sortedProjects.length,
      mapRect.width / Math.max(1, mapRect.height)
    );
    const cellGap = Math.max(8, Math.round(14 * scale));
    const cellW = Math.floor((mapRect.width - cellGap * (cols - 1)) / cols);
    const cellH = Math.floor((mapRect.height - cellGap * (rows - 1)) / rows);

    for (let i = 0; i < sortedProjects.length; i++) {
      const proj = sortedProjects[i];
      const col = i % cols;
      const row = Math.floor(i / cols);
      const rect: WallRect = {
        x: mapRect.x + col * (cellW + cellGap),
        y: mapRect.y + row * (cellH + cellGap),
        width: cellW,
        height: cellH
      };
      const innerPad = Math.max(8, Math.round(12 * scale));
      const pHeaderH = Math.max(38, Math.round(52 * scale));
      const pHeaderRect: WallRect = {
        x: rect.x + innerPad,
        y: rect.y + innerPad,
        width: Math.max(40, rect.width - innerPad * 2),
        height: Math.min(pHeaderH, Math.floor(rect.height * 0.34))
      };

      const fieldX = rect.x + innerPad;
      const fieldY = pHeaderRect.y + pHeaderRect.height + Math.max(6, Math.round(8 * scale));
      const fieldW = Math.max(40, rect.width - innerPad * 2);
      const fieldH = Math.max(40, rect.y + rect.height - innerPad - fieldY);
      const centerX = fieldX + fieldW / 2;
      const centerY = fieldY + fieldH / 2;
      const maxOrbitR = Math.max(14, Math.min(fieldW, fieldH) / 2 - Math.max(12, Math.round(20 * scale)));

      const projThreads = threadsByProject.get(proj.project_id) ?? [];
      const colorIndex = hashWallId(proj.project_id) % WALL_MAX_PROJECTS;
      const active =
        proj.running_turns > 0 ||
        proj.open_threads > 0 ||
        projThreads.some((t) => t.status.toLowerCase() !== 'done');

      projectLayouts.push({
        project: proj,
        rect,
        headerRect: pHeaderRect,
        orbitCenterX: centerX,
        orbitCenterY: centerY,
        orbitRadius: maxOrbitR,
        stageIndex: resolveProjectStageIndex(proj.stage),
        colorIndex,
        active,
        threadIds: projThreads.map((t) => t.thread_id)
      });

      placeThreadsInsideField(
        projThreads,
        proj.project_id,
        colorIndex,
        { x: fieldX, y: fieldY, width: fieldW, height: fieldH },
        scale,
        threadLayouts
      );
    }
  } else if (orphanThreads.length > 0) {
    placeThreadsInsideField(
      orphanThreads,
      '',
      0,
      mapRect,
      scale,
      threadLayouts
    );
  }

  return {
    width,
    height,
    scale,
    mode: params.mode,
    headerRect,
    footerRect,
    mapRect,
    sidePanelRect,
    projectsPanelRect,
    livePanelRect,
    ambientSummaryRect,
    ambientScheduleRect,
    projects: projectLayouts,
    threads: threadLayouts
  };
}

/**
 * Deterministic, collision-free thread placement inside a project's inner orbit field:
 * - For small thread counts (1..6) that fit on one orbit ring with guaranteed separation, places
 *   nodes on a clean circular orbit (preserving v3's iconic solar-orbit motion design).
 * - For denser thread counts (e.g. 7..40 threads in a single cell), deterministically places nodes
 *   on a collision-free inner grid with radius clamped strictly below half the cell pitch so
 *   `circlesOverlap(a, b)` is GUARANTEED false for every pair of threads!
 */
function placeThreadsInsideField(
  threads: readonly WallThreadRenderInput[],
  projectId: string,
  projectColorIndex: number,
  field: WallRect,
  scale: number,
  out: WallThreadLayout[]
): void {
  const n = threads.length;
  if (n === 0) return;

  const centerX = field.x + field.width / 2;
  const centerY = field.y + field.height / 2;
  const baseRadius = Math.max(6, Math.round(11 * scale));
  const minPad = Math.max(4, Math.round(6 * scale));

  // Single thread sits centered on its own crisp orbit.
  if (n === 1) {
    const t = threads[0];
    const r = Math.min(baseRadius, Math.floor(Math.min(field.width, field.height) * 0.22));
    const orbitR = Math.max(r + 4, Math.min(field.width, field.height) * 0.28);
    const { stepIndex, stepTotal } = inferStepProgress(t);
    out.push({
      thread: t,
      projectId,
      x: Math.round(centerX),
      y: Math.round(centerY),
      radius: Math.max(4, r),
      orbitCenterX: centerX,
      orbitCenterY: centerY,
      orbitRadius: orbitR,
      orbitAngleRad: 0,
      ringIndex: 0,
      colorIndex: projectColorIndex,
      stepIndex,
      stepTotal,
      waiting: isWaitingThread(t),
      redLine: isRedLineThread(t)
    });
    return;
  }

  // Try single circular orbit when n <= 6 and chord length guarantees zero overlap.
  const maxRingR = Math.min(field.width, field.height) / 2 - baseRadius - minPad;
  const chordForBase = maxRingR > 0 ? 2 * maxRingR * Math.sin(Math.PI / n) : 0;
  const minPitch = baseRadius * 2 + minPad;

  if (n <= 6 && maxRingR >= baseRadius + minPad && chordForBase >= minPitch) {
    // Deterministic starting phase from projectId so each project has a calm, stable orientation.
    const basePhase = ((hashWallId(projectId || 'wall') % 360) * Math.PI) / 180;
    const angleStep = (Math.PI * 2) / n;

    for (let i = 0; i < n; i++) {
      const t = threads[i];
      const angle = basePhase + i * angleStep;
      const x = Math.round(centerX + Math.cos(angle) * maxRingR);
      const y = Math.round(centerY + Math.sin(angle) * maxRingR);
      const { stepIndex, stepTotal } = inferStepProgress(t);
      out.push({
        thread: t,
        projectId,
        x,
        y,
        radius: baseRadius,
        orbitCenterX: centerX,
        orbitCenterY: centerY,
        orbitRadius: maxRingR,
        orbitAngleRad: angle,
        ringIndex: 0,
        colorIndex: projectColorIndex,
        stepIndex,
        stepTotal,
        waiting: isWaitingThread(t),
        redLine: isRedLineThread(t)
      });
    }
    return;
  }

  // Collision-free deterministic grid inside `field` for dense projects (up to 40 threads).
  const aspect = field.width / Math.max(1, field.height);
  const cols = Math.max(1, Math.ceil(Math.sqrt(n * aspect)));
  const rows = Math.max(1, Math.ceil(n / cols));
  const cellW = field.width / cols;
  const cellH = field.height / rows;
  const maxSafeRadius = Math.max(3, Math.floor(Math.min(cellW, cellH) * 0.36));
  const nodeR = Math.min(baseRadius, maxSafeRadius);

  for (let i = 0; i < n; i++) {
    const t = threads[i];
    const col = i % cols;
    const row = Math.floor(i / cols);
    const x = Math.round(field.x + (col + 0.5) * cellW);
    const y = Math.round(field.y + (row + 0.5) * cellH);
    const dx = x - centerX;
    const dy = y - centerY;
    const { stepIndex, stepTotal } = inferStepProgress(t);
    out.push({
      thread: t,
      projectId,
      x,
      y,
      radius: nodeR,
      orbitCenterX: centerX,
      orbitCenterY: centerY,
      orbitRadius: Math.hypot(dx, dy),
      orbitAngleRad: Math.atan2(dy, dx),
      ringIndex: row,
      colorIndex: projectColorIndex,
      stepIndex,
      stepTotal,
      waiting: isWaitingThread(t),
      redLine: isRedLineThread(t)
    });
  }
}

/**
 * Prioritize shared threads for the Full-mode rotating `LivePanel`:
 * red-line threads first, then waiting/needs-input threads, then most recently updated (deterministic tie-break by ID).
 */
export function selectLivePanelThreadOrder(
  sharedThreads: readonly WallThreadRenderInput[]
): WallThreadRenderInput[] {
  return [...sharedThreads].sort((a, b) => {
    const aRed = isRedLineThread(a) ? 0 : 1;
    const bRed = isRedLineThread(b) ? 0 : 1;
    if (aRed !== bRed) return aRed - bRed;

    const aWait = isWaitingThread(a) ? 0 : 1;
    const bWait = isWaitingThread(b) ? 0 : 1;
    if (aWait !== bWait) return aWait - bWait;

    if (a.updated_at !== b.updated_at) return b.updated_at - a.updated_at;
    return compareStableId(a.thread_id, b.thread_id);
  });
}
