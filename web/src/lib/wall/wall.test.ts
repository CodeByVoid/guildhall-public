// Comprehensive Vitest suite for WP-311 Web Wall (`/wall/`):
//   - Deterministic WallLayout (8 projects x 40 threads, 1080p & 4K, zero overlap, bounded buffers)
//   - WallCanvasRenderer with mock Canvas 2D across `full`, `summary`, and `ambient` modes
//   - Live CSS token palette resolution (light & dark, zero hardcoded hex)
//   - Build queue footer routes (`hub`, `node: ...`, `cloud: <runner name>`) & dynamic window times
//   - D2 private-thread exclusion across all 3 modes
//   - Pairing 6-char code flow, live `wall` stream + `< 2 s` mode switch via conformance WallStore
//   - Instant `4003` revocation return to pairing screen + token/snapshot wipe
//   - 8 GB hub `wall_on_hub` friendly guidance (`wall.pair.onHub`, ZERO raw `wall_on_hub`)
//   - Nightly `04:00` clean reload timer with injectable clock
//   - Bilingual `en` & `zh-Hans` verification (WallView & P18 › Walls Chrome kiosk snippet)

import { create, toBinary } from '@bufbuild/protobuf';
import { Code } from '@connectrpc/connect';
import { flushSync, mount, unmount } from 'svelte';
import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  EventSchema,
  ResyncSchema,
  ServerFrameSchema,
  SnapshotSchema,
  WelcomeSchema,
  type ServerFrame
} from '$lib/gen/guildhall/v1/stream_pb';
import {
  WallDeviceSchema,
  WallLineSchema,
  WallMode,
  WallProjectSchema,
  WallQueueSchema,
  WallSnapshotSchema,
  WallThreadSchema
} from '$lib/gen/guildhall/v1/wall_pb';
import { localeStore } from '$lib/l10n';
import { GuildError } from '$lib/net/errors';
import { StreamCloseCode, type WebSocketLike } from '$lib/net/stream';
import AdminHubPage from '$lib/pages/AdminHubPage.svelte';
import type { WallProjectState } from '$lib/state/reducers/types';
import type { WallState } from '$lib/state/reducers/wall';

import {
  buildChromeKioskCommand,
  circlesOverlap,
  computeMsUntilNightlyReload,
  computeWallLayout,
  createMemoryWallStorage,
  createWallStore,
  formatWallOnHubGuidance,
  generatePairingCode,
  isInAmbientWindow,
  rectsOverlap,
  resolveEffectiveWallMode,
  resolveWallPalette,
  RingBuffer,
  scheduleNightlyReload,
  WALL_MAX_DPR,
  WALL_MAX_PROJECTS,
  WALL_MAX_THREADS,
  WALL_PAIRING_ALPHABET,
  WallCanvasRenderer,
  WallController,
  type WallCanvasContext2D,
  type WallCssStyleSource,
  type WallQueueRenderInput,
  type WallThreadRenderInput
} from './index';
import WallView from './WallView.svelte';

// ---------- Deterministic Mock Canvas 2D & Fake WebSocket ----------

interface RecordedTextDraw {
  readonly text: string;
  readonly x: number;
  readonly y: number;
  readonly fillStyle: string;
  readonly font: string;
}

class MockCanvas2D implements WallCanvasContext2D {
  fillStyle: string | CanvasGradient | CanvasPattern = '';
  strokeStyle: string | CanvasGradient | CanvasPattern = '';
  lineWidth = 1;
  globalAlpha = 1;
  font = '';
  textAlign: CanvasTextAlign = 'left';
  textBaseline: CanvasTextBaseline = 'alphabetic';

  readonly texts: RecordedTextDraw[] = [];
  readonly fillStylesUsed = new Set<string>();
  readonly strokeStylesUsed = new Set<string>();
  rectOps = 0;
  arcOps = 0;

  save(): void {}
  restore(): void {}
  clearRect(): void {}
  fillRect(): void {
    this.rectOps += 1;
    if (typeof this.fillStyle === 'string' && this.fillStyle) {
      this.fillStylesUsed.add(this.fillStyle);
    }
  }
  strokeRect(): void {
    this.rectOps += 1;
    if (typeof this.strokeStyle === 'string' && this.strokeStyle) {
      this.strokeStylesUsed.add(this.strokeStyle);
    }
  }
  beginPath(): void {}
  closePath(): void {}
  moveTo(): void {}
  lineTo(): void {}
  arc(): void {
    this.arcOps += 1;
  }
  fill(): void {
    if (typeof this.fillStyle === 'string' && this.fillStyle) {
      this.fillStylesUsed.add(this.fillStyle);
    }
  }
  stroke(): void {
    if (typeof this.strokeStyle === 'string' && this.strokeStyle) {
      this.strokeStylesUsed.add(this.strokeStyle);
    }
  }
  fillText(text: string, x: number, y: number): void {
    this.texts.push({
      text,
      x,
      y,
      fillStyle: typeof this.fillStyle === 'string' ? this.fillStyle : '',
      font: this.font
    });
  }
  setLineDash(): void {}

  allRenderedText(): string {
    return this.texts.map((t) => t.text).join('\n');
  }
}

function makeCssStyleSource(vars: Record<string, string>): WallCssStyleSource {
  return {
    getPropertyValue: (name: string) => vars[name] ?? ''
  };
}

class FakeWebSocket implements WebSocketLike {
  binaryType = 'arraybuffer';
  readyState = 0;
  protocol = 'guildhall.v1';
  onopen: ((ev: unknown) => void) | null = null;
  onmessage: ((ev: { data: unknown }) => void) | null = null;
  onerror: ((ev: unknown) => void) | null = null;
  onclose: ((ev: { code: number; reason: string }) => void) | null = null;
  readonly sent: Array<string | ArrayBuffer | Uint8Array> = [];

  send(data: string | ArrayBuffer | Uint8Array): void {
    this.sent.push(data);
  }
  close(code = 1000, reason = ''): void {
    this.readyState = 3;
    this.onclose?.({ code, reason });
  }
  open(): void {
    this.readyState = 1;
    this.onopen?.({});
  }
  receiveFrame(frame: ServerFrame): void {
    const bytes = toBinary(ServerFrameSchema, frame);
    this.onmessage?.({ data: bytes });
  }
  serverClose(code: number, reason = ''): void {
    this.readyState = 3;
    this.onclose?.({ code, reason });
  }
}

function buildSampleProjects(count: number): WallProjectState[] {
  const stages = ['requirements', 'design', 'development', 'testing', 'release', 'retrospective'];
  const out: WallProjectState[] = [];
  for (let i = 0; i < count; i++) {
    out.push({
      project_id: `prj_${String(i + 1).padStart(2, '0')}`,
      name: `Project ${i + 1}`,
      stage: stages[i % stages.length],
      open_threads: 5,
      running_turns: i % 2 === 0 ? 2 : 1
    });
  }
  return out;
}

function buildSampleThreads(projectCount: number, totalThreads: number): WallThreadRenderInput[] {
  const out: WallThreadRenderInput[] = [];
  for (let i = 0; i < totalThreads; i++) {
    const pIdx = i % projectCount;
    out.push({
      thread_id: `thr_${String(i + 1).padStart(2, '0')}`,
      project_id: `prj_${String(pIdx + 1).padStart(2, '0')}`,
      title: `Shared thread title ${i + 1}`,
      status: i % 7 === 0 ? 'waiting' : 'running',
      active_member_names: [`Member${(i % 5) + 1}`],
      recent: [
        {
          sender_name: 'Lin',
          text: `Shared status update message ${i + 1}`,
          at: 1_797_120_000_000 + i * 1000,
          is_agent: false
        },
        {
          sender_name: 'Hermes',
          text: '```ts\nexport const ok = true;\n```',
          at: 1_797_120_000_500 + i * 1000,
          is_agent: true
        }
      ],
      updated_at: 1_797_120_001_000 + i * 1000,
      visibility: 'shared'
    });
  }
  return out;
}

function makeBaseWallState(overrides: Partial<WallState> = {}): WallState {
  return {
    topic: 'wall',
    last_seq: 1,
    has_snapshot: true,
    needs_resync: false,
    resync_reason: '',
    resync_from_seq: 0,
    last_outcome: 'snapshot',
    mode: 'WALL_MODE_FULL',
    scope: 'all',
    projects: buildSampleProjects(2),
    threads: buildSampleThreads(2, 3),
    queue: {
      length: 4,
      running_job_id: 'job_run_1',
      running_title: 'Archive iOS Release',
      running_route_label: 'cloud: gha-macos-arm64',
      log_tail: ['Compiling GuildKitWall...', 'Archive succeeded in 18s'],
      heavy_window_start: '22:00',
      heavy_window_end: '02:00',
      heavy_window_active: false,
      run_now_by_name: '',
      run_now_at: null
    },
    generated_at: 1_797_120_005_000,
    language: 'en',
    ...overrides
  };
}

let host: HTMLDivElement | null = null;
function mountHost(): HTMLDivElement {
  host = document.createElement('div');
  host.style.width = '1280px';
  host.style.height = '720px';
  document.body.appendChild(host);
  return host;
}

afterEach(() => {
  if (host) {
    host.remove();
    host = null;
  }
  localeStore.set('en');
  vi.useRealTimers();
});

// ---------- 1. WallLayout Deterministic Placement & Bounded Buffers ----------

describe('WP-311 WallLayout deterministic placement & bounded memory', () => {
  it('places 8 projects and 40 threads deterministically with ZERO overlaps on 1920x1080 and 3840x2160', () => {
    const projects = buildSampleProjects(8);
    const threads = buildSampleThreads(8, 40);

    for (const [w, h] of [
      [1920, 1080],
      [3840, 2160]
    ] as const) {
      const a = computeWallLayout({ width: w, height: h, mode: 'full', projects, threads });
      // Shuffle input order and verify coordinates stay bit-for-bit identical!
      const b = computeWallLayout({
        width: w,
        height: h,
        mode: 'full',
        projects: [...projects].reverse(),
        threads: [...threads].reverse()
      });

      expect(a.projects).toHaveLength(8);
      expect(a.threads).toHaveLength(40);
      expect(a.projects.map((p) => [p.project.project_id, p.rect])).toEqual(
        b.projects.map((p) => [p.project.project_id, p.rect])
      );
      expect(a.threads.map((t) => [t.thread.thread_id, t.x, t.y, t.radius])).toEqual(
        b.threads.map((t) => [t.thread.thread_id, t.x, t.y, t.radius])
      );

      // Zero overlap between top-level panels.
      const regions = [
        a.headerRect,
        a.footerRect,
        a.mapRect,
        a.projectsPanelRect,
        a.livePanelRect
      ];
      for (let i = 0; i < regions.length; i++) {
        for (let j = i + 1; j < regions.length; j++) {
          expect(rectsOverlap(regions[i], regions[j])).toBe(false);
        }
      }

      // Zero overlap between any pair of project rects.
      for (let i = 0; i < a.projects.length; i++) {
        for (let j = i + 1; j < a.projects.length; j++) {
          expect(rectsOverlap(a.projects[i].rect, a.projects[j].rect)).toBe(false);
        }
      }

      // Zero overlap between any pair of thread circles across all 40 threads.
      for (let i = 0; i < a.threads.length; i++) {
        for (let j = i + 1; j < a.threads.length; j++) {
          const ti = a.threads[i];
          const tj = a.threads[j];
          expect(circlesOverlap(ti.x, ti.y, ti.radius, tj.x, tj.y, tj.radius)).toBe(false);
        }
      }
    }
  });

  it('guarantees zero overlap even if all 40 threads concentrate in 1 project and enforces strict caps & bounded RingBuffer', () => {
    const projects = buildSampleProjects(12); // Over 8 cap
    const threads = buildSampleThreads(1, 55); // Over 40 cap, all in prj_01

    const layout = computeWallLayout({
      width: 1920,
      height: 1080,
      mode: 'full',
      projects,
      threads
    });

    expect(layout.projects.length).toBeLessThanOrEqual(WALL_MAX_PROJECTS);
    expect(layout.threads.length).toBeLessThanOrEqual(WALL_MAX_THREADS);

    for (let i = 0; i < layout.threads.length; i++) {
      for (let j = i + 1; j < layout.threads.length; j++) {
        const ti = layout.threads[i];
        const tj = layout.threads[j];
        expect(circlesOverlap(ti.x, ti.y, ti.radius, tj.x, tj.y, tj.radius)).toBe(false);
      }
    }

    // RingBuffer stays strictly bounded over 10,000 pushes (8-hour soak memory safety).
    const ring = new RingBuffer<number>(32);
    for (let i = 0; i < 10_000; i++) {
      ring.push(i);
    }
    expect(ring.length).toBe(32);
    const items = ring.toArray();
    expect(items[0]).toBe(10_000 - 32);
    expect(items[31]).toBe(9_999);

    // DPR is capped at 1.5 for 4K displays (Master Plan C33).
    expect(WallCanvasRenderer.computeSafeDpr(3)).toBe(WALL_MAX_DPR);
    expect(WallCanvasRenderer.computeSafeDpr(1)).toBe(1);
  });
});

// ---------- 2. WallCanvasRenderer: All 3 Modes, Footer, Live CSS Tokens, D2 Privacy ----------

describe('WP-311 WallCanvasRenderer modes, CSS tokens, build queue footer & D2 privacy', () => {
  it('resolves live CSS token variables cleanly for light and dark themes (zero hardcoded hex)', () => {
    const lightVars = makeCssStyleSource({
      '--gh-color-surface-canvas': 'rgb(249, 250, 251)',
      '--gh-color-surface-primary': 'rgb(255, 255, 255)',
      '--gh-color-text-primary': 'rgb(17, 24, 39)',
      '--gh-color-brand-primary': 'rgb(79, 70, 229)'
    });
    const darkVars = makeCssStyleSource({
      '--gh-color-surface-canvas': 'rgb(11, 15, 25)',
      '--gh-color-surface-primary': 'rgb(17, 24, 39)',
      '--gh-color-text-primary': 'rgb(249, 250, 251)',
      '--gh-color-brand-primary': 'rgb(129, 140, 248)'
    });

    const lightPalette = resolveWallPalette(lightVars);
    const darkPalette = resolveWallPalette(darkVars);

    expect(lightPalette.surfaceCanvas).toBe('rgb(249, 250, 251)');
    expect(darkPalette.surfaceCanvas).toBe('rgb(11, 15, 25)');
    expect(lightPalette.textPrimary).not.toBe(darkPalette.textPrimary);

    const ctxDark = new MockCanvas2D();
    const rendererDark = new WallCanvasRenderer({ styleHost: darkVars });
    rendererDark.render(ctxDark, 1920, 1080, {
      state: makeBaseWallState(),
      nowMs: new Date(2026, 11, 13, 14, 0, 0).getTime(),
      localNowDate: new Date(2026, 11, 13, 14, 0, 0),
      locale: 'en'
    });
    expect(ctxDark.fillStylesUsed.has('rgb(11, 15, 25)')).toBe(true);
  });

  it('renders Full mode (default) with shared thread message text, code snippet & build log tail; switching to Summary removes ALL message text immediately', () => {
    const store = createWallStore();
    const renderer = new WallCanvasRenderer();
    const daytime = new Date(2026, 11, 13, 14, 30, 0);

    // Step 1: Receive UNSPECIFIED mode snapshot -> defaults to WALL_MODE_FULL (R51)
    store.applyFrame(
      create(ServerFrameSchema, {
        frame: {
          case: 'snapshot',
          value: create(SnapshotSchema, {
            topic: 'wall',
            seq: 1n,
            state: {
              case: 'wall',
              value: create(WallSnapshotSchema, {
                mode: WallMode.UNSPECIFIED,
                scope: 'all',
                language: 'en',
                generatedAt: BigInt(daytime.getTime()),
                projects: [
                  create(WallProjectSchema, {
                    projectId: 'prj_core',
                    name: 'Guild Hall Core',
                    stage: 'development',
                    openThreads: 2,
                    runningTurns: 1
                  })
                ],
                threads: [
                  create(WallThreadSchema, {
                    threadId: 'thr_shared_1',
                    projectId: 'prj_core',
                    title: 'Ship Canvas 2D wall renderer',
                    status: 'running',
                    activeMemberNames: ['Lin'],
                    updatedAt: BigInt(daytime.getTime()),
                    recent: [
                      create(WallLineSchema, {
                        senderName: 'Lin',
                        text: 'Verify full mode message text renders cleanly',
                        at: BigInt(daytime.getTime()),
                        isAgent: false
                      }),
                      create(WallLineSchema, {
                        senderName: 'Hermes',
                        text: '```ts\nconst wallMode = "full";\n```',
                        at: BigInt(daytime.getTime() + 1000),
                        isAgent: true
                      })
                    ]
                  })
                ],
                queue: create(WallQueueSchema, {
                  length: 3,
                  runningJobId: 'job_ios_1',
                  runningTitle: 'Archive iOS Release',
                  runningRouteLabel: 'cloud: gha-runner-01',
                  logTail: ['Compiling WallScene.swift...', 'Build succeeded with 0 warnings'],
                  heavyWindowStart: '22:00',
                  heavyWindowEnd: '02:00',
                  heavyWindowActive: false
                })
              })
            }
          })
        }
      })
    );

    const ctxFull = new MockCanvas2D();
    const repFull = renderer.render(ctxFull, 1920, 1080, {
      state: store.current(),
      nowMs: daytime.getTime(),
      localNowDate: daytime,
      locale: 'en'
    });

    const fullText = ctxFull.allRenderedText();
    expect(repFull.effectiveMode).toBe('full');
    expect(repFull.drewMessageText).toBe(true);
    expect(repFull.drewLogTail).toBe(true);
    expect(fullText).toContain('Ship Canvas 2D wall renderer');
    expect(fullText).toContain('Verify full mode message text renders cleanly');
    expect(fullText).toContain('const wallMode = "full";');
    expect(fullText).toContain('Build succeeded with 0 warnings');

    // Step 2: Admin switches device to SUMMARY -> Resync + new Snapshot arrives immediately
    store.applyFrame(
      create(ServerFrameSchema, {
        frame: {
          case: 'resync',
          value: create(ResyncSchema, { topic: 'wall', reason: 'permission_changed' })
        }
      })
    );
    expect(store.current().needs_resync).toBe(true);

    store.applyFrame(
      create(ServerFrameSchema, {
        frame: {
          case: 'snapshot',
          value: create(SnapshotSchema, {
            topic: 'wall',
            seq: 2n,
            state: {
              case: 'wall',
              value: create(WallSnapshotSchema, {
                mode: WallMode.SUMMARY,
                scope: 'all',
                language: 'en',
                generatedAt: BigInt(daytime.getTime() + 500),
                projects: [
                  create(WallProjectSchema, {
                    projectId: 'prj_core',
                    name: 'Guild Hall Core',
                    stage: 'development',
                    openThreads: 2,
                    runningTurns: 1
                  })
                ],
                threads: [
                  create(WallThreadSchema, {
                    threadId: 'thr_shared_1',
                    projectId: 'prj_core',
                    // Even if wire carries a title, summary mode must render ZERO message text & ZERO titles!
                    title: 'Ship Canvas 2D wall renderer',
                    status: 'running',
                    activeMemberNames: ['Lin'],
                    updatedAt: BigInt(daytime.getTime() + 500),
                    recent: [
                      create(WallLineSchema, {
                        senderName: 'Lin',
                        text: 'MUST_NOT_APPEAR_IN_SUMMARY',
                        at: BigInt(daytime.getTime() + 500),
                        isAgent: false
                      })
                    ]
                  })
                ],
                queue: create(WallQueueSchema, {
                  length: 3,
                  runningJobId: 'job_ios_1',
                  runningTitle: 'Archive iOS Release',
                  runningRouteLabel: 'cloud: gha-runner-01',
                  logTail: ['MUST_NOT_APPEAR_LOG_TAIL'],
                  heavyWindowStart: '22:00',
                  heavyWindowEnd: '02:00',
                  heavyWindowActive: false
                })
              })
            }
          })
        }
      })
    );

    const ctxSummary = new MockCanvas2D();
    const repSummary = renderer.render(ctxSummary, 1920, 1080, {
      state: store.current(),
      nowMs: daytime.getTime() + 500,
      localNowDate: daytime,
      locale: 'en'
    });

    const summaryText = ctxSummary.allRenderedText();
    expect(repSummary.effectiveMode).toBe('summary');
    expect(repSummary.drewMessageText).toBe(false);
    expect(repSummary.drewLogTail).toBe(false);
    expect(summaryText).not.toContain('MUST_NOT_APPEAR_IN_SUMMARY');
    expect(summaryText).not.toContain('MUST_NOT_APPEAR_LOG_TAIL');
    expect(summaryText).not.toContain('Ship Canvas 2D wall renderer');
    expect(summaryText).toContain('Summary');
    expect(summaryText).toContain('Step ');
  });

  it('auto-activates Ambient mode at configured ambient_start (default 19:00 -> 04:00) and draws day summary + tomorrow schedule', () => {
    const renderer = new WallCanvasRenderer();
    const state = makeBaseWallState({ mode: 'WALL_MODE_FULL' });

    // 18:30 with default ambient_start 19:00 -> still Full
    const t1830 = new Date(2026, 11, 13, 18, 30, 0);
    expect(resolveEffectiveWallMode('WALL_MODE_FULL', t1830, '19:00', '04:00')).toBe('full');
    // 18:30 with custom per-device ambient_start 18:00 -> Ambient!
    expect(resolveEffectiveWallMode('WALL_MODE_FULL', t1830, '18:00', '04:00')).toBe('ambient');
    // 19:00 with default 19:00 -> Ambient!
    const t1900 = new Date(2026, 11, 13, 19, 0, 0);
    expect(isInAmbientWindow(t1900, '19:00', '04:00')).toBe(true);
    // 03:59 -> still Ambient; 04:00 -> exits Ambient!
    expect(isInAmbientWindow(new Date(2026, 11, 14, 3, 59, 0), '19:00', '04:00')).toBe(true);
    expect(isInAmbientWindow(new Date(2026, 11, 14, 4, 0, 0), '19:00', '04:00')).toBe(false);

    const ctxAmbient = new MockCanvas2D();
    const rep = renderer.render(ctxAmbient, 1920, 1080, {
      state,
      ambientStart: '19:00',
      nowMs: t1900.getTime(),
      localNowDate: t1900,
      locale: 'en'
    });

    const text = ctxAmbient.allRenderedText();
    expect(rep.effectiveMode).toBe('ambient');
    expect(rep.drewMessageText).toBe(false);
    expect(rep.drewLogTail).toBe(false);
    expect(text).toContain('Today at a glance');
    expect(text).toContain("Tomorrow's schedule");
    expect(text).toContain('Heavy-job window 22:00–02:00');
    expect(text).toContain('04:00');
    expect(text).not.toContain('Shared status update message');
  });

  it('renders build queue footer with cloud: <runner name>, next 2 queued jobs, and dynamic 22:00–02:00 window (ZERO 01:00/05:00) in en & zh-Hans', () => {
    const renderer = new WallCanvasRenderer();
    const daytime = new Date(2026, 11, 13, 15, 0, 0);
    const queueOverride: WallQueueRenderInput = {
      length: 5,
      running_job_id: 'job_1',
      running_title: 'Windows MSIX Release',
      running_route_label: 'cloud: gha-win-builder',
      log_tail: ['Packaging MSIX...'],
      heavy_window_start: '22:00',
      heavy_window_end: '02:00',
      heavy_window_active: false,
      run_now_by_name: '',
      run_now_at: null,
      waiting_count: 4,
      next_queued: [
        {
          job_id: 'job_2',
          kind: 'ios',
          title: 'iOS TestFlight',
          route_label: "node: Lin's Mac Studio",
          position: 1
        },
        {
          job_id: 'job_3',
          kind: 'web',
          title: 'Web Bundle',
          route_label: 'hub',
          position: 2
        }
      ]
    };

    // English check
    const ctxEn = new MockCanvas2D();
    const repEn = renderer.render(ctxEn, 1920, 1080, {
      state: makeBaseWallState(),
      queueOverride,
      nowMs: daytime.getTime(),
      localNowDate: daytime,
      locale: 'en'
    });
    const textEn = ctxEn.allRenderedText();
    expect(repEn.footerWindowLine).toBe('Heavy-job window 22:00–02:00');
    expect(textEn).toContain('cloud: gha-win-builder');
    expect(textEn).toContain("node: Lin's Mac Studio");
    expect(textEn).toContain('(hub)');
    expect(textEn).toContain('+2 waiting');
    expect(textEn).toContain('Heavy-job window 22:00–02:00');
    expect(textEn).not.toContain('01:00');
    expect(textEn).not.toContain('05:00');

    // zh-Hans check
    const ctxZh = new MockCanvas2D();
    const repZh = renderer.render(ctxZh, 1920, 1080, {
      state: makeBaseWallState({ language: 'zh-Hans' }),
      queueOverride,
      nowMs: daytime.getTime(),
      localNowDate: daytime,
      locale: 'zh-Hans'
    });
    const textZh = ctxZh.allRenderedText();
    expect(repZh.footerWindowLine).toBe('重型任务窗口 22:00–02:00');
    expect(textZh).toContain('cloud: gha-win-builder');
    expect(textZh).toContain('重型任务窗口 22:00–02:00');
    expect(textZh).not.toContain('01:00');
    expect(textZh).not.toContain('05:00');
  });

  it('enforces D2 privacy barrier: private thread NEVER appears in full, summary, or ambient mode', () => {
    const renderer = new WallCanvasRenderer();
    const daytime = new Date(2026, 11, 13, 11, 0, 0);

    const mixedThreads: WallThreadRenderInput[] = [
      {
        thread_id: 'thr_shared_ok',
        project_id: 'prj_01',
        title: 'Public roadmap thread',
        status: 'running',
        active_member_names: ['Lin'],
        recent: [
          { sender_name: 'Lin', text: 'Shared visible discussion', at: daytime.getTime(), is_agent: false }
        ],
        updated_at: daytime.getTime(),
        visibility: 'shared'
      },
      {
        thread_id: 'thr_private_secret',
        project_id: 'prj_01',
        title: 'PRIVATE_CANARY_TITLE_DO_NOT_SHOW',
        status: 'red_line',
        active_member_names: ['Owner'],
        recent: [
          {
            sender_name: 'Owner',
            text: 'PRIVATE_CANARY_MESSAGE_999',
            at: daytime.getTime() + 5000,
            is_agent: false
          }
        ],
        updated_at: daytime.getTime() + 5000,
        visibility: 'private'
      },
      {
        thread_id: 'thr_private_flag',
        project_id: 'prj_01',
        title: 'PRIVATE_FLAG_TITLE_777',
        status: 'waiting',
        active_member_names: ['Admin'],
        recent: [
          {
            sender_name: 'Admin',
            text: 'PRIVATE_FLAG_MESSAGE_777',
            at: daytime.getTime() + 6000,
            is_agent: false
          }
        ],
        updated_at: daytime.getTime() + 6000,
        is_private: true
      }
    ];

    for (const mode of ['WALL_MODE_FULL', 'WALL_MODE_SUMMARY', 'WALL_MODE_AMBIENT'] as const) {
      const ctx = new MockCanvas2D();
      const rep = renderer.render(ctx, 1920, 1080, {
        state: makeBaseWallState({ mode }),
        threadsOverride: mixedThreads,
        nowMs: daytime.getTime(),
        localNowDate: daytime,
        locale: 'en'
      });
      const rendered = ctx.allRenderedText();
      expect(rep.threadCount).toBe(1);
      expect(rendered).not.toContain('thr_private_secret');
      expect(rendered).not.toContain('PRIVATE_CANARY_TITLE_DO_NOT_SHOW');
      expect(rendered).not.toContain('PRIVATE_CANARY_MESSAGE_999');
      expect(rendered).not.toContain('PRIVATE_FLAG_TITLE_777');
      expect(rendered).not.toContain('PRIVATE_FLAG_MESSAGE_777');
      if (mode === 'WALL_MODE_FULL') {
        expect(rendered).toContain('Shared visible discussion');
      }
    }
  });
});

// ---------- 3. WallController: Pairing, Stream, Mode Switch, 4003 Revoke, wall_on_hub, Nightly 04:00 ----------

describe('WP-311 WallController pairing, revocation, 8 GB hub guidance & nightly 04:00 reload', () => {
  it('generates valid 6-char pairing codes, pairs into full mode, switches modes on wall.updated, and returns immediately on 4003 revoke (wiping token & snapshot)', async () => {
    const code = generatePairingCode(() => new Uint8Array([0, 1, 2, 3, 4, 5]));
    expect(code).toHaveLength(6);
    for (const ch of code) {
      expect(WALL_PAIRING_ALPHABET.includes(ch)).toBe(true);
    }

    const storage = createMemoryWallStorage();
    const sockets: FakeWebSocket[] = [];
    const daytime = new Date(2026, 11, 13, 13, 0, 0);

    const ctrl = new WallController({
      hubOrigin: 'https://hub.example.ts.net',
      storage,
      now: () => daytime.getTime(),
      nowDate: () => daytime,
      requestPairingCode: async () => ({
        code: 'ABCD23',
        expiresAt: daytime.getTime() + 600_000,
        wallUrl: 'https://hub.example.ts.net/wall/'
      }),
      pairWall: async (req) => ({
        wall: create(WallDeviceSchema, {
          id: 'wall_tv_1',
          name: req.name || 'Team room TV',
          scope: 'all',
          mode: WallMode.FULL,
          ambientStart: '19:00',
          appVersion: '0.1.0-web-wall'
        }),
        wallToken: 'ghw1.secret-wall-token'
      }),
      webSocketFactory: () => {
        const ws = new FakeWebSocket();
        sockets.push(ws);
        return ws;
      }
    });

    await ctrl.start();
    expect(ctrl.current().phase).toBe('unpaired');
    expect(ctrl.current().pairingCode).toBe('ABCD23');

    // Pair with the 6-char code -> connects to `wall` stream in `full` mode by default
    const ok = await ctrl.pairWithCode({ pairingCode: 'ABCD23', name: 'Room TV' });
    expect(ok).toBe(true);
    expect(storage.loadCredential()?.wallToken).toBe('ghw1.secret-wall-token');
    expect(ctrl.current().configuredMode).toBe('full');
    expect(sockets).toHaveLength(1);

    const ws = sockets[0];
    ws.open();
    ws.receiveFrame(
      create(ServerFrameSchema, {
        frame: {
          case: 'welcome',
          value: create(WelcomeSchema, {
            protocolVersion: 1,
            serverTime: BigInt(daytime.getTime()),
            bootId: 'boot_1'
          })
        }
      })
    );
    expect(ctrl.current().phase).toBe('connected');

    // Receive full snapshot -> persisted in cache
    ws.receiveFrame(
      create(ServerFrameSchema, {
        frame: {
          case: 'snapshot',
          value: create(SnapshotSchema, {
            topic: 'wall',
            seq: 1n,
            state: {
              case: 'wall',
              value: create(WallSnapshotSchema, {
                mode: WallMode.FULL,
                scope: 'all',
                language: 'en',
                generatedAt: BigInt(daytime.getTime()),
                threads: [
                  create(WallThreadSchema, {
                    threadId: 'thr_1',
                    projectId: 'prj_1',
                    title: 'Live thread',
                    status: 'running',
                    recent: [
                      create(WallLineSchema, {
                        senderName: 'Lin',
                        text: 'Hello room',
                        at: BigInt(daytime.getTime()),
                        isAgent: false
                      })
                    ]
                  })
                ]
              })
            }
          })
        }
      })
    );
    expect(ctrl.current().effectiveMode).toBe('full');
    expect(ctrl.current().wallState.threads[0].recent[0].text).toBe('Hello room');
    expect(storage.loadSnapshot()).not.toBeNull();

    // Live wall.updated switches mode to summary immediately (< 2 s)
    ws.receiveFrame(
      create(ServerFrameSchema, {
        frame: {
          case: 'event',
          value: create(EventSchema, {
            topic: 'wall',
            seq: 2n,
            type: 'wall.updated',
            at: BigInt(daytime.getTime() + 200),
            payload: {
              case: 'wallUpdated',
              value: create(WallSnapshotSchema, {
                mode: WallMode.SUMMARY,
                scope: 'all',
                language: 'en',
                generatedAt: BigInt(daytime.getTime() + 200),
                threads: [
                  create(WallThreadSchema, {
                    threadId: 'thr_1',
                    projectId: 'prj_1',
                    status: 'running'
                  })
                ]
              })
            }
          })
        }
      })
    );
    expect(ctrl.current().effectiveMode).toBe('summary');
    expect(ctrl.current().wallState.threads[0].recent).toEqual([]);

    // Admin revokes wall -> WebSocket closes with 4003 -> instant return to pairing screen + wipe token & cached snapshot!
    ws.serverClose(StreamCloseCode.DEVICE_REVOKED, 'wall revoked');
    await Promise.resolve();
    expect(ctrl.current().phase).toBe('unpaired');
    expect(ctrl.current().revokedNotice).toBe(true);
    expect(ctrl.current().credential).toBeNull();
    expect(storage.loadCredential()).toBeNull();
    expect(storage.loadSnapshot()).toBeNull();
    expect(ctrl.current().wallState.has_snapshot).toBe(false);

    ctrl.dispose();
  });

  it('never displays a local pairing code when hub is offline and completes full hub-issued pairing -> poll -> snapshot -> stream -> expire -> revoke -> re-pair lifecycle', async () => {
    // 1. Offline hub: MUST NOT invent a local code; pairingCode stays empty and fetch was attempted.
    const offlineFetch = vi.fn(async () => {
      throw new Error('test hub offline');
    });
    const offlineCtrl = new WallController({
      hubOrigin: 'https://hub.example.invalid',
      storage: createMemoryWallStorage(),
      randomBytes: (n) => Uint8Array.from({ length: n }, (_, i) => i),
      fetch: offlineFetch as unknown as typeof fetch
    });
    await offlineCtrl.start();
    expect(offlineFetch).toHaveBeenCalledTimes(1);
    expect(offlineCtrl.current().phase).toBe('unpaired');
    expect(offlineCtrl.current().pairingCode).toBe('');
    expect(offlineCtrl.current().pairingError).not.toBe('');
    offlineCtrl.dispose();

    // 2. 8 GB hub-local HTTP 412 wall_on_hub -> friendly hub_blocked guidance with ZERO raw wall_on_hub.
    const blockedFetch = vi.fn(async () =>
      new Response(
        JSON.stringify({
          code: 'failed_precondition',
          reason: 'wall_on_hub',
          guidance_key: 'wall.pair.onHub',
          wall_url: 'https://hub.example.ts.net/wall/',
          message: 'wall disabled on 8 GB hub'
        }),
        { status: 412, headers: { 'Content-Type': 'application/json' } }
      )
    );
    const blockedCtrl = new WallController({
      hubOrigin: 'https://hub.example.ts.net',
      storage: createMemoryWallStorage(),
      fetch: blockedFetch as unknown as typeof fetch
    });
    await blockedCtrl.start();
    expect(blockedCtrl.current().phase).toBe('hub_blocked');
    expect(blockedCtrl.current().pairingCode).toBe('');
    expect(blockedCtrl.current().hubGuidance?.body).toContain('Apple TV');
    expect(blockedCtrl.current().hubGuidance?.body).not.toContain('wall_on_hub');
    blockedCtrl.dispose();

    // 3. Full hub-issued code -> pending poll -> admin confirmation -> paired handoff -> snapshot & live stream -> revoke -> re-pair.
    let startCount = 0;
    let pollCount = 0;
    const sockets: FakeWebSocket[] = [];
    const daytime = new Date(2026, 11, 13, 14, 0, 0);
    const mockFetch = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.endsWith('/wall/pairing/start')) {
        startCount += 1;
        return new Response(
          JSON.stringify({
            session_id: `wps_${startCount}`,
            poll_token: `ptok_${startCount}`,
            code: startCount === 1 ? 'HUB234' : 'HUB789',
            expires_at: daytime.getTime() + 600_000,
            wall_url: 'https://hub.example.ts.net/wall/',
            poll_interval_ms: 1500
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        );
      }
      if (url.endsWith('/wall/pairing/poll')) {
        pollCount += 1;
        if (pollCount === 1) {
          return new Response(JSON.stringify({ status: 'pending', code: 'HUB234' }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' }
          });
        }
        return new Response(
          JSON.stringify({
            status: 'paired',
            wall: {
              id: 'wal_hub_1',
              name: 'Conference TV',
              scope: 'all',
              mode: 'full',
              ambient_start: '19:00',
              language: 'en'
            },
            wall_token: 'ghw1.hub-paired-token'
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        );
      }
      throw new Error(`unexpected fetch url: ${url}`);
    });

    const snapshotFetched = vi.fn(async (tok: string) => {
      expect(tok).toBe('ghw1.hub-paired-token');
      return create(WallSnapshotSchema, {
        mode: WallMode.FULL,
        scope: 'all',
        language: 'en',
        generatedAt: BigInt(daytime.getTime()),
        threads: [
          create(WallThreadSchema, {
            threadId: 'thr_shared_1',
            projectId: 'prj_1',
            title: 'Paired Snapshot Thread',
            status: 'running'
          })
        ]
      });
    });

    const storage = createMemoryWallStorage();
    const ctrl = new WallController({
      hubOrigin: 'https://hub.example.ts.net',
      storage,
      now: () => daytime.getTime(),
      nowDate: () => daytime,
      fetch: mockFetch as unknown as typeof fetch,
      fetchSnapshot: snapshotFetched,
      webSocketFactory: () => {
        const ws = new FakeWebSocket();
        sockets.push(ws);
        return ws;
      }
    });

    await ctrl.start();
    expect(ctrl.current().phase).toBe('unpaired');
    expect(ctrl.current().pairingCode).toBe('HUB234');

    // First poll: pending
    expect(await ctrl.pollPairingOnce()).toBe(false);
    expect(ctrl.current().phase).toBe('unpaired');

    // Second poll: admin confirmed -> receives wall_token, saves credential, fetches snapshot & opens stream!
    expect(await ctrl.pollPairingOnce()).toBe(true);
    await Promise.resolve();
    expect(storage.loadCredential()?.wallToken).toBe('ghw1.hub-paired-token');
    expect(snapshotFetched).toHaveBeenCalledTimes(1);
    expect(ctrl.current().wallState.threads[0]?.title).toBe('Paired Snapshot Thread');
    expect(sockets).toHaveLength(1);

    // Revoke -> wipes credential + snapshot and requests a fresh hub code ('HUB789') for re-pairing!
    sockets[0].open();
    sockets[0].serverClose(StreamCloseCode.DEVICE_REVOKED, 'revoked');
    await new Promise((r) => setTimeout(r, 10));
    expect(storage.loadCredential()).toBeNull();
    expect(ctrl.current().revokedNotice).toBe(true);
    expect(ctrl.current().pairingCode).toBe('HUB789');

    // Expiry -> poll returns 'expired' and controller automatically requests a fresh code!
    mockFetch.mockImplementationOnce(async () =>
      new Response(JSON.stringify({ status: 'expired' }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' }
      })
    );
    mockFetch.mockImplementationOnce(async () =>
      new Response(
        JSON.stringify({
          session_id: 'wps_3',
          poll_token: 'ptok_3',
          code: 'NEW456',
          expires_at: daytime.getTime() + 600_000,
          wall_url: 'https://hub.example.ts.net/wall/',
          poll_interval_ms: 1500
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );
    await ctrl.pollPairingOnce();
    await new Promise((r) => setTimeout(r, 10));
    expect(ctrl.current().pairingCode).toBe('NEW456');

    ctrl.dispose();
  });

  it('handles 8 GB hub wall_on_hub error with friendly wall.pair.onHub guidance in en & zh-Hans and ZERO raw wall_on_hub text', async () => {
    const hubUrl = 'https://guildhall-hub.tailnet.ts.net/wall/';
    const onHubErr = new GuildError({
      code: Code.FailedPrecondition,
      reason: 'wall_on_hub',
      rawReason: 'wall_on_hub',
      message: 'Hub local wall disabled on 8 GB baseline',
      params: {
        guidance_key: 'wall.pair.onHub',
        wallUrl: hubUrl
      },
      link: hubUrl
    });

    const ctrl = new WallController({
      storage: createMemoryWallStorage(),
      initialLocale: 'en',
      requestPairingCode: async () => {
        throw onHubErr;
      }
    });

    await ctrl.start();
    const snapEn = ctrl.current();
    expect(snapEn.phase).toBe('hub_blocked');
    expect(snapEn.hubGuidance?.key).toBe('wall.pair.onHub');
    expect(snapEn.hubGuidance?.body).toContain('Apple TV');
    expect(snapEn.hubGuidance?.body).toContain(hubUrl);
    expect(snapEn.hubGuidance?.title).not.toContain('wall_on_hub');
    expect(snapEn.hubGuidance?.body).not.toContain('wall_on_hub');

    // Switch to zh-Hans -> localized guidance, still ZERO raw wall_on_hub
    ctrl.setLocale('zh-Hans');
    const snapZh = ctrl.current();
    expect(snapZh.hubGuidance?.body).toContain('Apple TV');
    expect(snapZh.hubGuidance?.body).toContain(hubUrl);
    expect(snapZh.hubGuidance?.body).toContain('电视墙');
    expect(snapZh.hubGuidance?.body).not.toContain('wall_on_hub');

    // Verify helper directly across both locales
    expect(formatWallOnHubGuidance('en', hubUrl, 'wall.pair.onHub').body).not.toContain('wall_on_hub');
    expect(formatWallOnHubGuidance('zh-Hans', hubUrl, 'wall.pair.onHub').body).not.toContain('wall_on_hub');

    ctrl.dispose();

    // Also verify wall_on_hub returned from AuthService.PairWall shows friendly guidance with ZERO raw code
    const ctrlPair = new WallController({
      storage: createMemoryWallStorage(),
      initialLocale: 'en',
      requestPairingCode: async () => ({
        code: 'PAIR23',
        expiresAt: Date.now() + 600_000,
        wallUrl: hubUrl
      }),
      pairWall: async () => {
        throw onHubErr;
      }
    });
    await ctrlPair.start();
    const paired = await ctrlPair.pairWithCode({ pairingCode: 'PAIR23' });
    expect(paired).toBe(false);
    expect(ctrlPair.current().phase).toBe('hub_blocked');
    expect(ctrlPair.current().hubGuidance?.body).toContain(hubUrl);
    expect(ctrlPair.current().hubGuidance?.body).not.toContain('wall_on_hub');
    ctrlPair.dispose();
  });

  it('draws bilingual Reconnecting overlay over frozen map on transient disconnect', () => {
    const renderer = new WallCanvasRenderer();
    const daytime = new Date(2026, 11, 13, 12, 0, 0);

    const ctxEn = new MockCanvas2D();
    renderer.render(ctxEn, 1920, 1080, {
      state: makeBaseWallState(),
      connectionPhase: 'reconnecting',
      nowMs: daytime.getTime(),
      localNowDate: daytime,
      locale: 'en'
    });
    expect(ctxEn.allRenderedText()).toContain('Reconnecting…');

    const ctxZh = new MockCanvas2D();
    renderer.render(ctxZh, 1920, 1080, {
      state: makeBaseWallState({ language: 'zh-Hans' }),
      connectionPhase: 'reconnecting',
      nowMs: daytime.getTime(),
      localNowDate: daytime,
      locale: 'zh-Hans'
    });
    expect(ctxZh.allRenderedText()).toContain('正在重新连接…');
  });

  it('schedules nightly 04:00 hub-local clean reload accurately with injectable clock and avoids reload loops', () => {
    vi.useFakeTimers();

    // 1. At 03:59:30 local time -> fires in exactly 30,000 ms at 04:00:00
    const beforeReload = new Date(2026, 11, 13, 3, 59, 30, 0);
    const { delayMs } = computeMsUntilNightlyReload(beforeReload, '04:00');
    expect(delayMs).toBe(30_000);

    const onReload = vi.fn();
    const handle = scheduleNightlyReload({
      targetHHMM: '04:00',
      now: () => beforeReload,
      onReload
    });

    vi.advanceTimersByTime(29_999);
    expect(onReload).not.toHaveBeenCalled();
    vi.advanceTimersByTime(1);
    expect(onReload).toHaveBeenCalledTimes(1);
    handle.cancel();

    // 2. At 04:00:00 local time (immediately after reload) -> schedules for tomorrow 04:00:00 (~24h, zero loop!)
    const atReload = new Date(2026, 11, 13, 4, 0, 0, 0);
    const nextDay = computeMsUntilNightlyReload(atReload, '04:00');
    expect(nextDay.delayMs).toBe(24 * 60 * 60 * 1000);

    // 3. Cancellation prevents firing
    const cancelledSpy = vi.fn();
    const cancelHandle = scheduleNightlyReload({
      targetHHMM: '04:00',
      now: () => beforeReload,
      onReload: cancelledSpy
    });
    cancelHandle.cancel();
    expect(cancelHandle.cancelled).toBe(true);
    vi.advanceTimersByTime(60_000);
    expect(cancelledSpy).not.toHaveBeenCalled();
  });
});

// ---------- 4. Svelte UI Integration: WallView & P18 › Walls Kiosk Snippet (en & zh-Hans) ----------

describe('WP-311 WallView kiosk UI & P18 › Walls Chrome kiosk snippet (en & zh-Hans)', () => {
  it('WallView renders pairing code, 8 GB guidance (zero raw wall_on_hub), and live canvas in en & zh-Hans', async () => {
    const ctrl = new WallController({
      storage: createMemoryWallStorage(),
      initialLocale: 'en',
      fetchSnapshot: async () => null,
      webSocketFactory: () => new FakeWebSocket(),
      requestPairingCode: async () => ({
        code: 'ZXCV89',
        expiresAt: Date.now() + 600_000,
        wallUrl: 'https://hub.team.ts.net/wall/'
      })
    });
    await ctrl.start();

    const target = mountHost();
    const inst = mount(WallView, {
      target,
      props: { controller: ctrl, disableRafLoop: true }
    });
    flushSync();

    // Unpaired pairing screen in en
    expect(target.querySelector('[data-testid="wall-pairing-code"]')?.textContent?.trim()).toBe('ZXCV89');
    expect(target.querySelector('[data-testid="wall-pairing-hint"]')?.textContent).toContain('Admin');

    // Switch to zh-Hans
    localeStore.set('zh-Hans');
    ctrl.setLocale('zh-Hans');
    flushSync();
    expect(target.querySelector('[data-testid="wall-pairing-hint"]')?.textContent).toContain('电视墙');

    // Trigger 8 GB hub guidance screen -> NEVER contains raw wall_on_hub
    ctrl.showWallOnHubGuidance('https://hub.team.ts.net/wall/', 'wall.pair.onHub');
    flushSync();
    const guidanceEl = target.querySelector('[data-testid="wall-on-hub-guidance"]');
    expect(guidanceEl).not.toBeNull();
    expect(guidanceEl?.textContent).toContain('Apple TV');
    expect(guidanceEl?.textContent).toContain('https://hub.team.ts.net/wall/');
    expect(target.textContent).not.toContain('wall_on_hub');

    // Switch to live paired state -> renders full-viewport read-only canvas
    ctrl.connectWithCredential({
      wallId: 'wall_live_1',
      wallToken: 'ghw1.live-token',
      name: 'Team Room TV',
      scope: 'all',
      mode: 'full',
      ambientStart: '19:00',
      language: 'en'
    });
    flushSync();
    expect(target.querySelector('[data-testid="wall-canvas"]')).not.toBeNull();

    unmount(inst);
    ctrl.dispose();
  });

  it('P18 AdminHubPage Walls tab renders bilingual Chrome --kiosk launch instructions without raw wall_on_hub', () => {
    expect(buildChromeKioskCommand('https://hub.team.ts.net/wall/')).toContain('--kiosk');

    const target = mountHost();
    const inst = mount(AdminHubPage, {
      target,
      props: {
        initialTab: 'walls',
        initialData: { walls: [] },
        isAdminOverride: true,
        onlineOverride: true
      }
    });
    flushSync();

    const kioskBlock = target.querySelector('[data-testid="p18-walls-kiosk-instructions"]');
    expect(kioskBlock).not.toBeNull();
    expect(target.querySelector('[data-testid="p18-walls-kiosk-url"]')?.textContent).toContain('/wall/');
    expect(target.querySelector('[data-testid="p18-walls-kiosk-cmd"]')?.textContent).toContain('--kiosk');
    expect(kioskBlock?.textContent).toContain('04:00');
    expect(target.textContent).not.toContain('wall_on_hub');

    localeStore.set('zh-Hans');
    flushSync();
    expect(kioskBlock?.textContent).toContain('Chrome 全屏大屏');
    expect(kioskBlock?.textContent).toContain('04:00');
    expect(target.textContent).not.toContain('wall_on_hub');

    unmount(inst);
  });
});
