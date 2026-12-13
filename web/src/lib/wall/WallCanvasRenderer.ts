// Canvas 2D TV Wall Renderer (WP-311, Dev Plan §12.1–§12.12, Master Plan C33, R51, D2).
//
// Features:
//   - Reads live theme palette exclusively from CSS custom properties (`--gh-*`), light & dark.
//   - Renders all 3 V6 modes cleanly:
//       * `full` (default): project map + orbiting comets + thread titles + rotating LivePanel
//         with shared message text, replies, code snippets, and running build log tails.
//       * `summary`: counts, stages, step labels, and build queue routes ONLY — ZERO message text,
//         ZERO thread titles, ZERO build log tail.
//       * `ambient`: calm day summary & tomorrow's schedule (auto-activated during
//         `[ambient_start, 04:00)`, default `19:00` -> `04:00` hub local time).
//   - Build queue footer: running job, next 2 queued jobs with route labels (`hub`, `node: <name>`,
//     `cloud: <runner name>`), and dynamic configured window line (ZERO hardcoded `01:00`/`05:00`).
//   - D2 Privacy hard barrier: private threads are filtered out before layout & drawing in every mode.
//   - Bounded memory: fixed RingBuffer for frame times; DPR capped at 1.5; adaptive 60->30 fps guard.

import { formatClockTime, normalizeLocale, translate, type Locale } from '$lib/l10n';
import { wallCopyOf } from './copy';
import {
  computeWallLayout,
  selectLivePanelThreadOrder,
  type WallLayoutResult,
  type WallProjectLayout,
  type WallRect,
  type WallThreadLayout
} from './WallLayout';
import { resolveWallPalette, type WallCssStyleSource, type WallPalette } from './WallPalette';
import {
  computeWallHeaderCounts,
  deriveAmbientData,
  extractCodeSnippetLines,
  filterAndProjectWallThreads,
  formatWallRouteLabel,
  formatWallWindowLine,
  isCodeWallLine,
  resolveEffectiveWallMode,
  RingBuffer,
  truncateWallText,
  WALL_DEFAULT_AMBIENT_START,
  WALL_MAX_DPR,
  WALL_MAX_FRAME_SAMPLES,
  WALL_MAX_LOG_TAIL_LINES,
  WALL_MAX_NEXT_QUEUED,
  WALL_MAX_PROJECTS,
  WALL_MAX_RECENT_CHARS,
  WALL_MAX_RECENT_PER_THREAD,
  WALL_NIGHTLY_RELOAD_TIME,
  type WallEffectiveMode,
  type WallPulseEvent,
  type WallQueueRenderInput,
  type WallRenderState,
  type WallThreadRenderInput
} from './types';

/** Minimal Canvas 2D surface interface (satisfied by browser CanvasRenderingContext2D and Vitest mocks). */
export interface WallCanvasContext2D {
  fillStyle: string | CanvasGradient | CanvasPattern;
  strokeStyle: string | CanvasGradient | CanvasPattern;
  lineWidth: number;
  globalAlpha: number;
  font: string;
  textAlign: CanvasTextAlign;
  textBaseline: CanvasTextBaseline;
  save(): void;
  restore(): void;
  clearRect(x: number, y: number, w: number, h: number): void;
  fillRect(x: number, y: number, w: number, h: number): void;
  strokeRect(x: number, y: number, w: number, h: number): void;
  beginPath(): void;
  closePath(): void;
  moveTo(x: number, y: number): void;
  lineTo(x: number, y: number): void;
  arc(x: number, y: number, radius: number, startAngle: number, endAngle: number, counterclockwise?: boolean): void;
  fill(): void;
  stroke(): void;
  fillText(text: string, x: number, y: number, maxWidth?: number): void;
  setLineDash?(segments: number[]): void;
  rect?(x: number, y: number, w: number, h: number): void;
  clip?(): void;
  scale?(x: number, y: number): void;
}

export interface WallRendererOptions {
  /** Host element or style source used to resolve live `--gh-*` theme tokens. */
  readonly styleHost?: HTMLElement | WallCssStyleSource | null;
  /** Live panel thread rotation interval in ms (default 15_000 ms per Dev Plan §12.12). */
  readonly livePanelRotateMs?: number;
  /** Injectable performance timer for deterministic frame-time tracking. */
  readonly perfNow?: () => number;
}

export interface WallRenderReport {
  readonly effectiveMode: WallEffectiveMode;
  readonly projectCount: number;
  readonly threadCount: number;
  readonly drewMessageText: boolean;
  readonly drewLogTail: boolean;
  readonly footerWindowLine: string;
  readonly frameTimeMs: number;
  readonly degraded30fps: boolean;
  readonly layout: WallLayoutResult;
}

const DEFAULT_LIVE_ROTATE_MS = 15_000;
const ADAPTIVE_FRAME_BUDGET_MS = 20;

export class WallCanvasRenderer {
  private readonly styleHost: HTMLElement | WallCssStyleSource | null;
  private readonly livePanelRotateMs: number;
  private readonly perfNow: () => number;
  private readonly frameTimes = new RingBuffer<number>(WALL_MAX_FRAME_SAMPLES);
  private degraded30fps = false;

  constructor(options: WallRendererOptions = {}) {
    this.styleHost = options.styleHost ?? null;
    this.livePanelRotateMs = options.livePanelRotateMs ?? DEFAULT_LIVE_ROTATE_MS;
    this.perfNow =
      options.perfNow ??
      (() => (typeof performance !== 'undefined' ? performance.now() : Date.now()));
  }

  get isDegraded30fps(): boolean {
    return this.degraded30fps;
  }

  get recordedFrameSampleCount(): number {
    return this.frameTimes.length;
  }

  /** Clamp browser devicePixelRatio to `<= 1.5` on 4K displays (Master Plan C33). */
  static computeSafeDpr(rawDpr: number): number {
    if (!Number.isFinite(rawDpr) || rawDpr <= 0) return 1;
    return Math.min(WALL_MAX_DPR, Math.max(1, rawDpr));
  }

  /** Render one complete frame of the TV wall scene cleanly into `ctx`. */
  render(
    ctx: WallCanvasContext2D,
    viewportWidth: number,
    viewportHeight: number,
    input: WallRenderState
  ): WallRenderReport {
    const t0 = this.perfNow();
    const width = Math.max(640, Math.round(viewportWidth));
    const height = Math.max(360, Math.round(viewportHeight));
    const palette = resolveWallPalette(this.styleHost);
    const locale = normalizeLocale(input.locale ?? input.state.language ?? 'en');
    const clock24h = input.clock24h ?? true;
    const nowDate = input.localNowDate ?? new Date(input.nowMs);
    const elapsedMs = input.elapsedMs ?? 0;

    // 1. Resolve effective mode (configured mode + device ambient_start schedule).
    const ambientStart = input.ambientStart === undefined ? WALL_DEFAULT_AMBIENT_START : input.ambientStart;
    const ambientEnd = input.ambientEnd ?? WALL_NIGHTLY_RELOAD_TIME;
    const effectiveMode = resolveEffectiveWallMode(
      input.state.mode,
      nowDate,
      ambientStart,
      ambientEnd
    );

    // 2. D2 Defense-in-depth private thread exclusion & strict mode text projection.
    const rawThreads: readonly WallThreadRenderInput[] = input.threadsOverride ?? input.state.threads;
    const safeThreads = filterAndProjectWallThreads(
      rawThreads,
      effectiveMode,
      input.privateThreadIds
    );
    const safeProjects = input.state.projects.slice(0, WALL_MAX_PROJECTS);
    const queue: WallQueueRenderInput | null =
      input.queueOverride !== undefined ? input.queueOverride : input.state.queue;

    // 3. Deterministic, zero-overlap layout calculation.
    const layout = computeWallLayout({
      width,
      height,
      mode: effectiveMode,
      projects: safeProjects,
      threads: safeThreads
    });

    const headerCounts = computeWallHeaderCounts(safeProjects, safeThreads);
    const windowLine = formatWallWindowLine(queue, locale, input.nowMs, clock24h);

    let drewMessageText = false;
    let drewLogTail = false;

    // 4. Clear and fill token canvas background.
    ctx.save();
    ctx.clearRect(0, 0, width, height);
    ctx.fillStyle = palette.surfaceCanvas;
    ctx.fillRect(0, 0, width, height);

    // 5. Header bar (common across all modes).
    this.drawHeader(
      ctx,
      layout,
      palette,
      effectiveMode,
      headerCounts,
      locale,
      input.nowMs,
      clock24h
    );

    // 6. Mode-specific main viewport body.
    if (effectiveMode === 'ambient') {
      const ambientData =
        input.ambientData ?? deriveAmbientData(
          { ...input.state, projects: safeProjects, threads: safeThreads },
          queue,
          nowDate,
          locale
        );
      this.drawAmbientBody(ctx, layout, palette, ambientData, locale, input.nowMs, clock24h);
    } else {
      // Map with project zones, thread orbits, comets, beacons, pulses.
      this.drawMapRegion(
        ctx,
        layout,
        palette,
        effectiveMode,
        locale,
        elapsedMs,
        input.pulses ?? [],
        input.nowMs
      );

      // Right top: Projects panel with 6-part stage bars.
      this.drawProjectsPanel(ctx, layout, palette, locale);

      // Right bottom: Full-mode LivePanel (messages, code, build log tail) OR Summary counts only.
      if (effectiveMode === 'full') {
        const res = this.drawFullLivePanel(
          ctx,
          layout,
          palette,
          safeThreads,
          safeProjects,
          queue,
          locale,
          input.nowMs,
          clock24h,
          input.spotlightIndex
        );
        drewMessageText = res.drewMessageText;
        drewLogTail = res.drewLogTail;
      } else {
        this.drawSummaryPanel(ctx, layout, palette, safeThreads, queue, locale);
      }
    }

    // 7. Build queue footer (running job, next 2 queued jobs with route labels, dynamic window line).
    this.drawBuildQueueFooter(
      ctx,
      layout,
      palette,
      effectiveMode,
      queue,
      windowLine,
      locale
    );

    // 8. Reconnecting overlay over frozen map when network drops (Master Plan C33).
    if (input.connectionPhase === 'reconnecting') {
      this.drawReconnectOverlay(ctx, width, height, layout.scale, palette, locale);
    }

    ctx.restore();

    // 9. Bounded frame-time telemetry & adaptive 30 fps guard.
    const frameTimeMs = Math.max(0, this.perfNow() - t0);
    this.frameTimes.push(frameTimeMs);
    this.updateAdaptiveFrameBudget();

    return {
      effectiveMode,
      projectCount: layout.projects.length,
      threadCount: layout.threads.length,
      drewMessageText,
      drewLogTail,
      footerWindowLine: windowLine,
      frameTimeMs,
      degraded30fps: this.degraded30fps,
      layout
    };
  }

  private updateAdaptiveFrameBudget(): void {
    if (this.frameTimes.length < 30) return;
    let sum = 0;
    let count = 0;
    this.frameTimes.forEach((ms) => {
      sum += ms;
      count += 1;
    });
    const avg = count > 0 ? sum / count : 0;
    this.degraded30fps = avg > ADAPTIVE_FRAME_BUDGET_MS;
  }

  private scaledPx(basePx: number, scale: number, minPx = 10): number {
    return Math.max(minPx, Math.round(basePx * Math.max(0.7, scale)));
  }

  private drawRoundedCard(
    ctx: WallCanvasContext2D,
    rect: WallRect,
    radius: number,
    fill: string,
    stroke: string,
    lineWidth = 1
  ): void {
    const r = Math.min(radius, rect.width / 2, rect.height / 2);
    ctx.beginPath();
    ctx.moveTo(rect.x + r, rect.y);
    ctx.lineTo(rect.x + rect.width - r, rect.y);
    ctx.arc(rect.x + rect.width - r, rect.y + r, r, -Math.PI / 2, 0);
    ctx.lineTo(rect.x + rect.width, rect.y + rect.height - r);
    ctx.arc(rect.x + rect.width - r, rect.y + rect.height - r, r, 0, Math.PI / 2);
    ctx.lineTo(rect.x + r, rect.y + rect.height);
    ctx.arc(rect.x + r, rect.y + rect.height - r, r, Math.PI / 2, Math.PI);
    ctx.lineTo(rect.x, rect.y + r);
    ctx.arc(rect.x + r, rect.y + r, r, Math.PI, Math.PI * 1.5);
    ctx.closePath();
    ctx.fillStyle = fill;
    ctx.fill();
    if (lineWidth > 0) {
      ctx.strokeStyle = stroke;
      ctx.lineWidth = lineWidth;
      ctx.stroke();
    }
  }

  private drawHeader(
    ctx: WallCanvasContext2D,
    layout: WallLayoutResult,
    palette: WallPalette,
    mode: WallEffectiveMode,
    counts: {
      readonly projectsRunning: number;
      readonly agentsWorking: number;
      readonly threadsLive: number;
      readonly peopleOnline: number;
    },
    locale: Locale,
    nowMs: number,
    clock24h: boolean
  ): void {
    const r = layout.headerRect;
    const s = layout.scale;
    const padX = Math.max(12, Math.round(20 * s));

    this.drawRoundedCard(ctx, r, palette.radiusCardPx * s, palette.surfacePrimary, palette.borderDefault);

    // Left: App title & mode pill.
    const titlePx = this.scaledPx(palette.baseTitleLargePx, s, 14);
    const labelPx = this.scaledPx(palette.baseCaptionPx, s, 10);
    const kpiValPx = this.scaledPx(palette.baseTitleLargePx, s, 14);

    ctx.textAlign = 'left';
    ctx.textBaseline = 'middle';
    ctx.fillStyle = palette.textPrimary;
    ctx.font = `700 ${titlePx}px ${palette.fontSans}`;
    ctx.fillText(translate(locale, 'common.appName'), r.x + padX, r.y + r.height * 0.42);

    const modeLabel =
      mode === 'full'
        ? translate(locale, 'wall.mode.full')
        : mode === 'summary'
          ? translate(locale, 'wall.mode.summary')
          : translate(locale, 'wall.mode.ambient');

    ctx.fillStyle = mode === 'ambient' ? palette.textMuted : palette.brandPrimary;
    ctx.font = `600 ${labelPx}px ${palette.fontSans}`;
    ctx.fillText(
      `${modeLabel} · ${wallCopyOf(locale, 'readOnlyBadge')}`,
      r.x + padX,
      r.y + r.height * 0.74
    );

    // Center: Four top-line KPI counts (Master Plan C33).
    if (mode !== 'ambient') {
      const kpis = [
        { label: wallCopyOf(locale, 'projectsRunning'), value: String(counts.projectsRunning), color: palette.brandPrimary },
        { label: wallCopyOf(locale, 'agentsWorking'), value: String(counts.agentsWorking), color: palette.statusSuccess },
        { label: wallCopyOf(locale, 'threadsLive'), value: String(counts.threadsLive), color: palette.statusInfo },
        { label: wallCopyOf(locale, 'peopleOnline'), value: String(counts.peopleOnline), color: palette.accentAi }
      ];
      const stripStartX = r.x + Math.round(r.width * 0.28);
      const stripWidth = Math.round(r.width * 0.56);
      const slotW = stripWidth / kpis.length;

      for (let i = 0; i < kpis.length; i++) {
        const kx = stripStartX + i * slotW;
        ctx.textAlign = 'left';
        ctx.fillStyle = kpis[i].color;
        ctx.font = `700 ${kpiValPx}px ${palette.fontSans}`;
        ctx.fillText(kpis[i].value, kx, r.y + r.height * 0.38);

        ctx.fillStyle = palette.textSecondary;
        ctx.font = `500 ${labelPx}px ${palette.fontSans}`;
        ctx.fillText(kpis[i].label, kx, r.y + r.height * 0.73, slotW - 10);
      }
    }

    // Right: Hub clock.
    const clockText = formatClockTime(nowMs, locale, clock24h);
    ctx.textAlign = 'right';
    ctx.fillStyle = palette.textPrimary;
    ctx.font = `700 ${kpiValPx}px ${palette.fontMono}`;
    ctx.fillText(clockText, r.x + r.width - padX, r.y + r.height * 0.5);
  }

  private drawMapRegion(
    ctx: WallCanvasContext2D,
    layout: WallLayoutResult,
    palette: WallPalette,
    mode: WallEffectiveMode,
    locale: Locale,
    elapsedMs: number,
    pulses: readonly WallPulseEvent[],
    nowMs: number
  ): void {
    const s = layout.scale;

    if (layout.projects.length === 0) {
      this.drawRoundedCard(
        ctx,
        layout.mapRect,
        palette.radiusCardPx * s,
        palette.surfacePrimary,
        palette.borderDefault
      );
      ctx.textAlign = 'center';
      ctx.textBaseline = 'middle';
      ctx.fillStyle = palette.textMuted;
      ctx.font = `500 ${this.scaledPx(palette.baseHeadlinePx, s, 12)}px ${palette.fontSans}`;
      ctx.fillText(
        wallCopyOf(locale, 'noProjects'),
        layout.mapRect.x + layout.mapRect.width / 2,
        layout.mapRect.y + layout.mapRect.height / 2
      );
      return;
    }

    // Draw each project zone.
    for (const projLayout of layout.projects) {
      this.drawProjectArea(ctx, projLayout, palette, s);
    }

    // Draw each orbiting thread node, step ticks, comet, waiting beacon, and (in full mode) title.
    for (const thrLayout of layout.threads) {
      this.drawThreadNode(ctx, thrLayout, palette, mode, locale, s, elapsedMs);
    }

    // Draw recent event pulses (bounded ring).
    for (const p of pulses) {
      const ageMs = nowMs - p.at;
      if (ageMs < 0 || ageMs > 4_000) continue;
      const target = layout.threads.find((t) => t.thread.thread_id === p.thread_id);
      if (!target) continue;
      const progress = ageMs / 4_000;
      const pulseR = target.radius + Math.round((26 * s) * progress);
      ctx.save();
      ctx.globalAlpha = Math.max(0.05, 1 - progress);
      ctx.beginPath();
      ctx.arc(target.x, target.y, pulseR, 0, Math.PI * 2);
      ctx.strokeStyle = this.pulseColor(p.kind, palette);
      ctx.lineWidth = Math.max(1.5, 2.5 * s);
      ctx.stroke();
      ctx.restore();
    }
  }

  private pulseColor(kind: WallPulseEvent['kind'], palette: WallPalette): string {
    switch (kind) {
      case 'tests_passed':
        return palette.statusSuccess;
      case 'tests_failed':
        return palette.statusFailed;
      case 'pr_merged':
        return palette.accentAi;
      default:
        return palette.brandPrimary;
    }
  }

  private drawProjectArea(
    ctx: WallCanvasContext2D,
    proj: WallProjectLayout,
    palette: WallPalette,
    scale: number
  ): void {
    const accent = palette.projectAccents[proj.colorIndex % palette.projectAccents.length];
    const fill = proj.active ? palette.surfacePrimary : palette.surfaceSecondary;
    const stroke = proj.active ? accent : palette.borderSubtle;

    ctx.save();
    ctx.globalAlpha = proj.active ? 1 : 0.72;
    this.drawRoundedCard(ctx, proj.rect, palette.radiusCardPx * scale, fill, stroke, proj.active ? 1.5 : 1);

    // Subtle project orbit ring guide.
    if (proj.orbitRadius >= 14) {
      ctx.beginPath();
      ctx.arc(proj.orbitCenterX, proj.orbitCenterY, proj.orbitRadius, 0, Math.PI * 2);
      ctx.strokeStyle = palette.borderSubtle;
      ctx.lineWidth = 1;
      ctx.setLineDash?.([4, 6]);
      ctx.stroke();
      ctx.setLineDash?.([]);
    }

    // Project header: name, stage tag, and 6-part stage bar.
    const h = proj.headerRect;
    const headPx = this.scaledPx(palette.baseHeadlinePx, scale, 11);
    const capPx = this.scaledPx(palette.baseCaptionPx, scale, 9);

    ctx.textAlign = 'left';
    ctx.textBaseline = 'top';
    ctx.fillStyle = palette.textPrimary;
    ctx.font = `600 ${headPx}px ${palette.fontSans}`;
    ctx.fillText(truncateWallText(proj.project.name || proj.project.project_id, 26), h.x, h.y, h.width * 0.68);

    ctx.textAlign = 'right';
    ctx.fillStyle = accent;
    ctx.font = `600 ${capPx}px ${palette.fontSans}`;
    ctx.fillText(
      `${proj.project.stage || 'dev'} · ${proj.project.running_turns}/${proj.project.open_threads}`,
      h.x + h.width,
      h.y + 2,
      h.width * 0.34
    );

    // 6-part stage bar.
    const barY = h.y + headPx + Math.max(5, Math.round(7 * scale));
    const barH = Math.max(4, Math.round(5 * scale));
    const segGap = Math.max(2, Math.round(4 * scale));
    const segW = Math.max(6, (h.width - segGap * 5) / 6);
    for (let sIdx = 0; sIdx < 6; sIdx++) {
      ctx.fillStyle = sIdx <= proj.stageIndex ? accent : palette.borderSubtle;
      ctx.fillRect(h.x + sIdx * (segW + segGap), barY, segW, barH);
    }

    ctx.restore();
  }

  private drawThreadNode(
    ctx: WallCanvasContext2D,
    node: WallThreadLayout,
    palette: WallPalette,
    mode: WallEffectiveMode,
    locale: Locale,
    scale: number,
    elapsedMs: number
  ): void {
    const accent = palette.projectAccents[node.colorIndex % palette.projectAccents.length];
    const isRunning =
      node.thread.status.toLowerCase() === 'running' ||
      node.thread.status.toLowerCase() === 'active';

    // Step tick marks around the thread node.
    const ringR = node.radius + Math.max(3, Math.round(5 * scale));
    ctx.beginPath();
    ctx.arc(node.x, node.y, ringR, 0, Math.PI * 2);
    ctx.strokeStyle = palette.borderDefault;
    ctx.lineWidth = 1;
    ctx.stroke();

    // Active comet orbiting the thread node (paused when waiting or red-line).
    if (isRunning && !node.waiting && !node.redLine) {
      const cometAngle = node.orbitAngleRad + (elapsedMs / 1800) % (Math.PI * 2);
      const cometX = node.x + Math.cos(cometAngle) * ringR;
      const cometY = node.y + Math.sin(cometAngle) * ringR;
      if (!this.degraded30fps) {
        const trailAngle = cometAngle - 0.55;
        ctx.beginPath();
        ctx.arc(node.x, node.y, ringR, trailAngle, cometAngle);
        ctx.strokeStyle = accent;
        ctx.lineWidth = Math.max(1.5, 2.2 * scale);
        ctx.stroke();
      }
      ctx.beginPath();
      ctx.arc(cometX, cometY, Math.max(2, Math.round(3 * scale)), 0, Math.PI * 2);
      ctx.fillStyle = palette.brandPrimary;
      ctx.fill();
    }

    // Core thread glyph: rose hexagon for red-line, amber beacon for waiting, solid circle otherwise.
    if (node.redLine) {
      this.drawHexagon(ctx, node.x, node.y, node.radius, palette.statusCritical, palette.statusCriticalTint);
    } else {
      ctx.beginPath();
      ctx.arc(node.x, node.y, node.radius, 0, Math.PI * 2);
      ctx.fillStyle = node.waiting ? palette.statusWaiting : accent;
      ctx.fill();
      if (node.waiting) {
        ctx.beginPath();
        ctx.arc(node.x, node.y, node.radius + Math.max(4, Math.round(6 * scale)), 0, Math.PI * 2);
        ctx.strokeStyle = palette.statusWaiting;
        ctx.lineWidth = Math.max(1.5, 2 * scale);
        ctx.stroke();
      }
    }

    // Labels beneath node:
    //   - Full mode: thread title + Step i/n
    //   - Summary mode: Step i/n + status label ONLY (ZERO thread title / ZERO message text!)
    const capPx = this.scaledPx(palette.baseCaptionPx, scale, 9);
    ctx.textAlign = 'center';
    ctx.textBaseline = 'top';
    ctx.font = `500 ${capPx}px ${palette.fontSans}`;
    const labelY = node.y + ringR + Math.max(2, Math.round(4 * scale));

    if (mode === 'full' && node.thread.title) {
      ctx.fillStyle = palette.textPrimary;
      ctx.fillText(truncateWallText(node.thread.title, 22), node.x, labelY);
      ctx.fillStyle = palette.textSecondary;
      const stepStr = node.thread.step_label
        ? `Step ${node.stepIndex}/${node.stepTotal} · ${truncateWallText(node.thread.step_label, 18)}`
        : `Step ${node.stepIndex}/${node.stepTotal}`;
      ctx.fillText(stepStr, node.x, labelY + capPx + 2);
    } else {
      // Summary mode: strictly step & status labels ONLY.
      ctx.fillStyle = palette.textSecondary;
      const statusText = node.redLine
        ? wallCopyOf(locale, 'statusRedLine')
        : node.waiting
          ? wallCopyOf(locale, 'statusWaiting')
          : isRunning
            ? wallCopyOf(locale, 'statusRunning')
            : wallCopyOf(locale, 'statusIdle');
      ctx.fillText(`Step ${node.stepIndex}/${node.stepTotal} · ${statusText}`, node.x, labelY);
    }
  }

  private drawHexagon(
    ctx: WallCanvasContext2D,
    cx: number,
    cy: number,
    r: number,
    stroke: string,
    fill: string
  ): void {
    ctx.beginPath();
    for (let i = 0; i < 6; i++) {
      const a = (Math.PI / 3) * i - Math.PI / 6;
      const x = cx + Math.cos(a) * r;
      const y = cy + Math.sin(a) * r;
      if (i === 0) ctx.moveTo(x, y);
      else ctx.lineTo(x, y);
    }
    ctx.closePath();
    ctx.fillStyle = fill;
    ctx.fill();
    ctx.strokeStyle = stroke;
    ctx.lineWidth = 2;
    ctx.stroke();
  }

  private drawProjectsPanel(
    ctx: WallCanvasContext2D,
    layout: WallLayoutResult,
    palette: WallPalette,
    locale: Locale
  ): void {
    const r = layout.projectsPanelRect;
    const s = layout.scale;
    const pad = Math.max(10, Math.round(16 * s));

    this.drawRoundedCard(ctx, r, palette.radiusCardPx * s, palette.surfacePrimary, palette.borderDefault);

    const headPx = this.scaledPx(palette.baseHeadlinePx, s, 12);
    const bodyPx = this.scaledPx(palette.baseBodyPx, s, 10);
    const capPx = this.scaledPx(palette.baseCaptionPx, s, 9);

    ctx.textAlign = 'left';
    ctx.textBaseline = 'top';
    ctx.fillStyle = palette.textPrimary;
    ctx.font = `700 ${headPx}px ${palette.fontSans}`;
    ctx.fillText(
      `${wallCopyOf(locale, 'projectsPanelTitle')} (${layout.projects.length})`,
      r.x + pad,
      r.y + pad
    );

    const listTop = r.y + pad + headPx + Math.max(8, Math.round(12 * s));
    const availH = Math.max(24, r.y + r.height - pad - listTop);
    const maxVisible = Math.min(layout.projects.length, WALL_MAX_PROJECTS);
    if (maxVisible === 0) {
      ctx.fillStyle = palette.textMuted;
      ctx.font = `400 ${bodyPx}px ${palette.fontSans}`;
      ctx.fillText(wallCopyOf(locale, 'noProjects'), r.x + pad, listTop);
      return;
    }

    const rowH = Math.max(24, Math.floor(availH / maxVisible));
    const innerW = r.width - pad * 2;
    const barW = Math.round(innerW * 0.34);

    for (let i = 0; i < maxVisible; i++) {
      const p = layout.projects[i];
      const y = listTop + i * rowH;
      const accent = palette.projectAccents[p.colorIndex % palette.projectAccents.length];

      ctx.textAlign = 'left';
      ctx.fillStyle = palette.textPrimary;
      ctx.font = `600 ${bodyPx}px ${palette.fontSans}`;
      ctx.fillText(truncateWallText(p.project.name || p.project.project_id, 22), r.x + pad, y, innerW * 0.44);

      ctx.fillStyle = palette.textSecondary;
      ctx.font = `500 ${capPx}px ${palette.fontSans}`;
      ctx.fillText(
        `${p.project.stage || 'dev'} · ${p.project.running_turns}/${p.project.open_threads}`,
        r.x + pad + innerW * 0.45,
        y + 2,
        innerW * 0.2
      );

      // 6-part mini stage bar on right.
      const bx = r.x + r.width - pad - barW;
      const by = y + Math.round(bodyPx * 0.35);
      const bh = Math.max(4, Math.round(6 * s));
      const sg = Math.max(2, Math.round(3 * s));
      const sw = Math.max(4, (barW - sg * 5) / 6);
      for (let st = 0; st < 6; st++) {
        ctx.fillStyle = st <= p.stageIndex ? accent : palette.borderSubtle;
        ctx.fillRect(bx + st * (sw + sg), by, sw, bh);
      }
    }
  }

  /**
   * Full-mode `LivePanel` (Dev Plan §12.12, Master Plan C33):
   * Rotates across shared threads (prioritizing waiting / red-line), showing thread title,
   * last 3 messages/replies, code snippets (monospace terminal tokens), and running build log tail.
   */
  private drawFullLivePanel(
    ctx: WallCanvasContext2D,
    layout: WallLayoutResult,
    palette: WallPalette,
    sharedThreads: readonly WallThreadRenderInput[],
    projects: readonly { readonly project_id: string; readonly name: string }[],
    queue: WallQueueRenderInput | null,
    locale: Locale,
    nowMs: number,
    clock24h: boolean,
    spotlightOverride?: number
  ): { drewMessageText: boolean; drewLogTail: boolean } {
    const r = layout.livePanelRect;
    const s = layout.scale;
    const pad = Math.max(10, Math.round(16 * s));

    this.drawRoundedCard(ctx, r, palette.radiusCardPx * s, palette.surfacePrimary, palette.brandBorder, 1.5);

    const headPx = this.scaledPx(palette.baseHeadlinePx, s, 12);
    const bodyPx = this.scaledPx(palette.baseBodyPx, s, 10);
    const capPx = this.scaledPx(palette.baseCaptionPx, s, 9);
    const monoPx = this.scaledPx(palette.baseMonoSmallPx, s, 9);

    ctx.textAlign = 'left';
    ctx.textBaseline = 'top';
    ctx.fillStyle = palette.brandPrimary;
    ctx.font = `700 ${headPx}px ${palette.fontSans}`;
    ctx.fillText(wallCopyOf(locale, 'liveThreadsTitle'), r.x + pad, r.y + pad);

    let cursorY = r.y + pad + headPx + Math.max(8, Math.round(10 * s));
    const innerW = r.width - pad * 2;
    const maxY = r.y + r.height - pad;
    let drewMessageText = false;
    let drewLogTail = false;

    const ordered = selectLivePanelThreadOrder(sharedThreads);
    const hasLogTail = Boolean(queue && queue.log_tail.length > 0);
    const logReserveH = hasLogTail ? Math.min(Math.round(r.height * 0.36), Math.max(80, Math.round(148 * s))) : 0;
    const msgMaxY = maxY - logReserveH - (hasLogTail ? Math.round(8 * s) : 0);

    if (ordered.length === 0) {
      ctx.fillStyle = palette.textMuted;
      ctx.font = `400 ${bodyPx}px ${palette.fontSans}`;
      ctx.fillText(wallCopyOf(locale, 'noActiveThreads'), r.x + pad, cursorY);
    } else {
      const rotIdx =
        spotlightOverride !== undefined
          ? Math.abs(spotlightOverride) % ordered.length
          : Math.floor(Math.max(0, nowMs) / this.livePanelRotateMs) % ordered.length;
      const featured = ordered[rotIdx];
      const projName =
        projects.find((p) => p.project_id === featured.project_id)?.name ?? featured.project_id;

      // Featured thread header.
      ctx.fillStyle = palette.textPrimary;
      ctx.font = `700 ${bodyPx + 1}px ${palette.fontSans}`;
      ctx.fillText(
        truncateWallText(featured.title || featured.thread_id, 46),
        r.x + pad,
        cursorY,
        innerW
      );
      cursorY += bodyPx + Math.max(4, Math.round(6 * s));

      ctx.fillStyle = palette.textSecondary;
      ctx.font = `500 ${capPx}px ${palette.fontSans}`;
      ctx.fillText(
        `${projName} · ${featured.status} · ${rotIdx + 1}/${ordered.length}`,
        r.x + pad,
        cursorY,
        innerW
      );
      cursorY += capPx + Math.max(8, Math.round(10 * s));

      // Recent messages / replies / code snippets (up to 3).
      const recent = featured.recent.slice(-WALL_MAX_RECENT_PER_THREAD);
      for (const line of recent) {
        if (cursorY + bodyPx > msgMaxY) break;
        const ts = line.at > 0 ? formatClockTime(line.at, locale, clock24h) : '';
        const meta = ts ? `${line.sender_name} · ${ts}` : line.sender_name;

        ctx.fillStyle = line.is_agent ? palette.accentAi : palette.statusInfo;
        ctx.font = `600 ${capPx}px ${palette.fontSans}`;
        ctx.fillText(meta, r.x + pad, cursorY, innerW);
        cursorY += capPx + Math.max(3, Math.round(4 * s));

        if (isCodeWallLine(line)) {
          const codeLines = extractCodeSnippetLines(line.text);
          const lineStep = monoPx + Math.max(2, Math.round(3 * s));
          const maxFit = Math.max(1, Math.floor((msgMaxY - cursorY - 8) / lineStep));
          const shown = codeLines.slice(0, maxFit);
          const boxH = shown.length * lineStep + Math.max(8, Math.round(10 * s));
          this.drawRoundedCard(
            ctx,
            { x: r.x + pad, y: cursorY, width: innerW, height: boxH },
            palette.radiusTagPx * s,
            palette.terminalBackground,
            palette.terminalBorder
          );
          ctx.fillStyle = palette.terminalText;
          ctx.font = `400 ${monoPx}px ${palette.fontMono}`;
          for (let li = 0; li < shown.length; li++) {
            ctx.fillText(
              truncateWallText(shown[li], 68),
              r.x + pad + Math.max(6, Math.round(8 * s)),
              cursorY + Math.max(4, Math.round(5 * s)) + li * lineStep,
              innerW - 14
            );
          }
          drewMessageText = true;
          cursorY += boxH + Math.max(6, Math.round(8 * s));
        } else {
          ctx.fillStyle = palette.textPrimary;
          ctx.font = `400 ${bodyPx}px ${palette.fontSans}`;
          const text = truncateWallText(line.text, WALL_MAX_RECENT_CHARS);
          ctx.fillText(text, r.x + pad, cursorY, innerW);
          drewMessageText = true;
          cursorY += bodyPx + Math.max(8, Math.round(10 * s));
        }
      }
    }

    // Running build job log tail in Full mode (up to 6–8 lines in monospace terminal tokens).
    if (hasLogTail && queue) {
      const logBoxY = maxY - logReserveH;
      const logRect: WallRect = {
        x: r.x + pad,
        y: logBoxY,
        width: innerW,
        height: logReserveH
      };
      this.drawRoundedCard(
        ctx,
        logRect,
        palette.radiusTagPx * s,
        palette.terminalBackground,
        palette.terminalBorder
      );

      const innerPad = Math.max(6, Math.round(10 * s));
      ctx.fillStyle = palette.terminalAccent;
      ctx.font = `600 ${capPx}px ${palette.fontMono}`;
      const logHeader = queue.running_title
        ? `${wallCopyOf(locale, 'buildLogTailTitle')} · ${truncateWallText(queue.running_title, 34)}`
        : wallCopyOf(locale, 'buildLogTailTitle');
      ctx.fillText(logHeader, logRect.x + innerPad, logRect.y + innerPad, innerW - innerPad * 2);

      const tailLines = queue.log_tail.slice(-WALL_MAX_LOG_TAIL_LINES);
      const lineStep = monoPx + Math.max(2, Math.round(3 * s));
      const logTextTop = logRect.y + innerPad + capPx + Math.max(4, Math.round(6 * s));
      const maxFit = Math.max(1, Math.floor((logRect.y + logRect.height - innerPad - logTextTop) / lineStep));
      const visibleLines = tailLines.slice(-maxFit);

      ctx.fillStyle = palette.terminalText;
      ctx.font = `400 ${monoPx}px ${palette.fontMono}`;
      for (let i = 0; i < visibleLines.length; i++) {
        ctx.fillText(
          truncateWallText(visibleLines[i], 72),
          logRect.x + innerPad,
          logTextTop + i * lineStep,
          innerW - innerPad * 2
        );
        drewLogTail = true;
      }
    }

    return { drewMessageText, drewLogTail };
  }

  /**
   * Summary-mode right panel (Dev Plan §12.5, §18.7):
   * Shows counts, stage & status breakdown ONLY — ZERO thread titles, ZERO message text, ZERO log tail.
   */
  private drawSummaryPanel(
    ctx: WallCanvasContext2D,
    layout: WallLayoutResult,
    palette: WallPalette,
    sharedThreads: readonly WallThreadRenderInput[],
    queue: WallQueueRenderInput | null,
    locale: Locale
  ): void {
    const r = layout.livePanelRect;
    const s = layout.scale;
    const pad = Math.max(10, Math.round(16 * s));

    this.drawRoundedCard(ctx, r, palette.radiusCardPx * s, palette.surfacePrimary, palette.borderDefault);

    const headPx = this.scaledPx(palette.baseHeadlinePx, s, 12);
    const kpiPx = this.scaledPx(palette.baseTitleLargePx, s, 14);
    const bodyPx = this.scaledPx(palette.baseBodyPx, s, 10);
    const capPx = this.scaledPx(palette.baseCaptionPx, s, 9);

    ctx.textAlign = 'left';
    ctx.textBaseline = 'top';
    ctx.fillStyle = palette.textPrimary;
    ctx.font = `700 ${headPx}px ${palette.fontSans}`;
    ctx.fillText(wallCopyOf(locale, 'summaryPanelTitle'), r.x + pad, r.y + pad);

    const waitingCount = sharedThreads.filter((t) => {
      const st = t.status.toLowerCase();
      return st === 'waiting' || st === 'needs_input' || st === 'red_line';
    }).length;

    const rows = [
      { label: wallCopyOf(locale, 'summaryActiveThreads'), value: String(sharedThreads.length), color: palette.statusInfo },
      { label: wallCopyOf(locale, 'summaryWaitingThreads'), value: String(waitingCount), color: palette.statusWaiting },
      { label: wallCopyOf(locale, 'summaryRunningJobs'), value: String(queue?.length ?? 0), color: palette.brandPrimary }
    ];

    let y = r.y + pad + headPx + Math.max(14, Math.round(18 * s));
    for (const row of rows) {
      ctx.fillStyle = row.color;
      ctx.font = `700 ${kpiPx}px ${palette.fontSans}`;
      ctx.fillText(row.value, r.x + pad, y);

      ctx.fillStyle = palette.textSecondary;
      ctx.font = `500 ${bodyPx}px ${palette.fontSans}`;
      ctx.fillText(row.label, r.x + pad + Math.max(44, Math.round(64 * s)), y + Math.round((kpiPx - bodyPx) / 2));
      y += kpiPx + Math.max(12, Math.round(16 * s));
    }

    ctx.fillStyle = palette.textMuted;
    ctx.font = `500 ${capPx}px ${palette.fontSans}`;
    ctx.fillText(wallCopyOf(locale, 'summaryNoTextNotice'), r.x + pad, r.y + r.height - pad - capPx);
  }

  /**
   * Ambient-mode view (Dev Plan §12.7, Master Plan C33):
   * Calm dimmed evening day summary & tomorrow's schedule — ZERO thread text or private threads.
   */
  private drawAmbientBody(
    ctx: WallCanvasContext2D,
    layout: WallLayoutResult,
    palette: WallPalette,
    ambient: {
      readonly day_summary: {
        readonly date: string;
        readonly active_projects: number;
        readonly shared_threads_live: number;
        readonly running_turns: number;
        readonly builds_queued: number;
      };
      readonly tomorrow_schedule: readonly {
        readonly kind: string;
        readonly label: string;
        readonly scheduled_at: string;
      }[];
    },
    locale: Locale,
    nowMs: number,
    clock24h: boolean
  ): void {
    const s = layout.scale;
    const pad = Math.max(16, Math.round(28 * s));
    const titlePx = this.scaledPx(palette.baseTitleLargePx, s, 16);
    const headPx = this.scaledPx(palette.baseHeadlinePx, s, 12);
    const bodyPx = this.scaledPx(palette.baseBodyPx, s, 11);
    const capPx = this.scaledPx(palette.baseCaptionPx, s, 10);

    // Left: Day summary card (dimmed calm surface).
    const left = layout.ambientSummaryRect;
    ctx.save();
    ctx.globalAlpha = 0.9;
    this.drawRoundedCard(ctx, left, palette.radiusCardPx * s, palette.surfaceSecondary, palette.borderSubtle);

    ctx.textAlign = 'left';
    ctx.textBaseline = 'top';
    ctx.fillStyle = palette.textSecondary;
    ctx.font = `600 ${capPx}px ${palette.fontSans}`;
    ctx.fillText(`${wallCopyOf(locale, 'ambientTitle')} · ${ambient.day_summary.date}`, left.x + pad, left.y + pad);

    ctx.fillStyle = palette.textPrimary;
    ctx.font = `700 ${titlePx}px ${palette.fontSans}`;
    ctx.fillText(wallCopyOf(locale, 'ambientDaySummaryTitle'), left.x + pad, left.y + pad + capPx + Math.round(10 * s));

    const metrics = [
      { label: wallCopyOf(locale, 'ambientActiveProjects'), value: String(ambient.day_summary.active_projects), color: palette.brandPrimary },
      { label: wallCopyOf(locale, 'ambientSharedThreads'), value: String(ambient.day_summary.shared_threads_live), color: palette.statusInfo },
      { label: wallCopyOf(locale, 'ambientRunningTurns'), value: String(ambient.day_summary.running_turns), color: palette.statusSuccess },
      { label: wallCopyOf(locale, 'ambientQueuedBuilds'), value: String(ambient.day_summary.builds_queued), color: palette.accentAi }
    ];

    let my = left.y + pad + capPx + titlePx + Math.max(24, Math.round(36 * s));
    for (const m of metrics) {
      ctx.fillStyle = m.color;
      ctx.font = `700 ${titlePx}px ${palette.fontMono}`;
      ctx.fillText(m.value, left.x + pad, my);

      ctx.fillStyle = palette.textSecondary;
      ctx.font = `500 ${headPx}px ${palette.fontSans}`;
      ctx.fillText(m.label, left.x + pad + Math.max(64, Math.round(88 * s)), my + Math.round((titlePx - headPx) / 2));
      my += titlePx + Math.max(16, Math.round(24 * s));
    }

    // Large quiet ambient clock at bottom-left.
    ctx.fillStyle = palette.textMuted;
    ctx.font = `600 ${titlePx}px ${palette.fontMono}`;
    ctx.fillText(formatClockTime(nowMs, locale, clock24h), left.x + pad, left.y + left.height - pad - titlePx);

    // Right: Tomorrow's schedule card.
    const right = layout.ambientScheduleRect;
    this.drawRoundedCard(ctx, right, palette.radiusCardPx * s, palette.surfaceSecondary, palette.borderSubtle);

    ctx.fillStyle = palette.textPrimary;
    ctx.font = `700 ${titlePx}px ${palette.fontSans}`;
    ctx.fillText(wallCopyOf(locale, 'ambientTomorrowTitle'), right.x + pad, right.y + pad);

    let sy = right.y + pad + titlePx + Math.max(20, Math.round(28 * s));
    const maxSy = right.y + right.height - pad - bodyPx;
    if (ambient.tomorrow_schedule.length === 0) {
      ctx.fillStyle = palette.textMuted;
      ctx.font = `400 ${bodyPx}px ${palette.fontSans}`;
      ctx.fillText(wallCopyOf(locale, 'ambientNoSchedule'), right.x + pad, sy);
    } else {
      for (const entry of ambient.tomorrow_schedule) {
        if (sy > maxSy) break;
        ctx.fillStyle = palette.brandPrimary;
        ctx.font = `700 ${bodyPx}px ${palette.fontMono}`;
        ctx.fillText(entry.scheduled_at, right.x + pad, sy);

        ctx.fillStyle = palette.textPrimary;
        ctx.font = `500 ${bodyPx}px ${palette.fontSans}`;
        ctx.fillText(
          truncateWallText(entry.label, 52),
          right.x + pad + Math.max(62, Math.round(84 * s)),
          sy,
          right.width - pad * 2 - Math.round(88 * s)
        );
        sy += bodyPx + Math.max(14, Math.round(20 * s));
      }
    }

    ctx.restore();
  }

  /**
   * Build queue footer (WP-304, WP-310, WP-311):
   * Shows running job + route label (`hub`, `node: <name>`, `cloud: <runner name>`),
   * next 2 queued jobs with route labels, `+N waiting`, and dynamic configured window line
   * (`Heavy-job window {start}–{end}` / `重型任务窗口 {start}–{end}` — ZERO hardcoded `01:00`/`05:00`).
   */
  private drawBuildQueueFooter(
    ctx: WallCanvasContext2D,
    layout: WallLayoutResult,
    palette: WallPalette,
    mode: WallEffectiveMode,
    queue: WallQueueRenderInput | null,
    windowLine: string,
    locale: Locale
  ): void {
    const r = layout.footerRect;
    const s = layout.scale;
    const padX = Math.max(12, Math.round(20 * s));
    const bodyPx = this.scaledPx(palette.baseBodyPx, s, 10);
    const capPx = this.scaledPx(palette.baseCaptionPx, s, 9);

    this.drawRoundedCard(ctx, r, palette.radiusCardPx * s, palette.surfacePrimary, palette.borderDefault);

    ctx.textAlign = 'left';
    ctx.textBaseline = 'middle';

    // Left/center: Running job + next 2 queued jobs with route labels.
    if (!queue || (!queue.running_job_id && queue.length <= 0)) {
      ctx.fillStyle = palette.textSecondary;
      ctx.font = `500 ${bodyPx}px ${palette.fontSans}`;
      ctx.fillText(wallCopyOf(locale, 'buildQueueIdle'), r.x + padX, r.y + r.height * 0.5);
    } else {
      const routeLabel = formatWallRouteLabel(queue.running_route_label, locale);
      const runningDesc =
        mode === 'full' && queue.running_title
          ? `${truncateWallText(queue.running_title, 34)} [${routeLabel}]`
          : queue.running_job_id
            ? `${queue.running_job_id} [${routeLabel}]`
            : `${wallCopyOf(locale, 'buildQueueTitle')} (${queue.length})`;

      ctx.fillStyle = palette.textPrimary;
      ctx.font = `600 ${bodyPx}px ${palette.fontSans}`;
      ctx.fillText(
        `${wallCopyOf(locale, 'buildQueueTitle')}: ${runningDesc}`,
        r.x + padX,
        r.y + r.height * 0.34,
        r.width * 0.6
      );

      // Next 2 queued jobs + overflow waiting count.
      const nextList = (queue.next_queued ?? [])
        .filter((j) => (j.visibility ?? '').toLowerCase() !== 'private')
        .slice(0, WALL_MAX_NEXT_QUEUED);

      const parts: string[] = [];
      for (let i = 0; i < nextList.length; i++) {
        const nj = nextList[i];
        const njRoute = formatWallRouteLabel(nj.route_label, locale);
        const njName =
          mode === 'full' && nj.title
            ? truncateWallText(nj.title, 20)
            : nj.kind || nj.job_id;
        parts.push(`#${nj.position || i + 1} ${njName} (${njRoute})`);
      }

      const remaining = Math.max(
        0,
        (queue.waiting_count ?? Math.max(0, queue.length - (queue.running_job_id ? 1 : 0))) - nextList.length
      );
      if (remaining > 0) {
        parts.push(`+${remaining} ${wallCopyOf(locale, 'moreWaitingSuffix')}`);
      }

      if (parts.length > 0) {
        ctx.fillStyle = palette.textSecondary;
        ctx.font = `500 ${capPx}px ${palette.fontSans}`;
        ctx.fillText(
          `${wallCopyOf(locale, 'nextUpLabel')}: ${parts.join(' · ')}`,
          r.x + padX,
          r.y + r.height * 0.72,
          r.width * 0.62
        );
      }
    }

    // Right: Dynamic exclusive-window footer line from configured `{start}` and `{end}`.
    if (windowLine) {
      ctx.textAlign = 'right';
      ctx.fillStyle = queue?.heavy_window_active ? palette.statusWarning : palette.textSecondary;
      ctx.font = `600 ${bodyPx}px ${palette.fontSans}`;
      ctx.fillText(windowLine, r.x + r.width - padX, r.y + r.height * 0.5, r.width * 0.36);
    }
  }

  private drawReconnectOverlay(
    ctx: WallCanvasContext2D,
    width: number,
    height: number,
    scale: number,
    palette: WallPalette,
    locale: Locale
  ): void {
    ctx.save();
    ctx.fillStyle = palette.surfaceScrim;
    ctx.fillRect(0, 0, width, height);

    const cardW = Math.min(width - 40, Math.round(460 * Math.max(0.8, scale)));
    const cardH = Math.round(112 * Math.max(0.8, scale));
    const cardRect: WallRect = {
      x: Math.round((width - cardW) / 2),
      y: Math.round((height - cardH) / 2),
      width: cardW,
      height: cardH
    };
    this.drawRoundedCard(
      ctx,
      cardRect,
      palette.radiusCardPx * scale,
      palette.surfaceElevated,
      palette.statusWarning,
      2
    );

    const headPx = this.scaledPx(palette.baseTitleLargePx, scale, 16);
    const bodyPx = this.scaledPx(palette.baseBodyPx, scale, 11);

    ctx.textAlign = 'center';
    ctx.textBaseline = 'middle';
    ctx.fillStyle = palette.textPrimary;
    ctx.font = `700 ${headPx}px ${palette.fontSans}`;
    ctx.fillText(wallCopyOf(locale, 'reconnectingOverlay'), width / 2, cardRect.y + cardH * 0.4);

    ctx.fillStyle = palette.textSecondary;
    ctx.font = `400 ${bodyPx}px ${palette.fontSans}`;
    ctx.fillText(wallCopyOf(locale, 'reconnectingSubtext'), width / 2, cardRect.y + cardH * 0.72);

    ctx.restore();
  }
}
