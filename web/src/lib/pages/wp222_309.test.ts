import { existsSync } from 'node:fs';
import { resolve as resolvePath } from 'node:path';
import { create } from '@bufbuild/protobuf';
import { flushSync, mount, unmount } from 'svelte';
import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  StageDocumentSchema,
  StageSchema,
  StageSnapshotSchema,
  StageState
} from '$lib/gen/guildhall/v1/archive_pb';
import {
  AutomationRunSchema,
  AutomationSchema,
  AutomationState,
  AutomationTemplateSchema
} from '$lib/gen/guildhall/v1/automation_pb';
import { ReportSchema, ReportState } from '$lib/gen/guildhall/v1/brief_pb';
import {
  BuildJobSchema,
  JobKind,
  JobState,
  QueueStatusSchema,
  RouteKind,
  RouteSchema
} from '$lib/gen/guildhall/v1/build_pb';
import { BlobRefSchema, MemberRefSchema } from '$lib/gen/guildhall/v1/common_pb';
import { DailyLogEntrySchema } from '$lib/gen/guildhall/v1/dailylog_pb';
import { LedgerDaySchema, MemberLedgerSchema } from '$lib/gen/guildhall/v1/ledger_pb';
import {
  AgentProfileSchema,
  GetPromptStatsResponseSchema,
  PromptItemSchema,
  SkillSchema
} from '$lib/gen/guildhall/v1/library_pb';
import { BuildNodeSchema, NodeOs, NodeState } from '$lib/gen/guildhall/v1/node_pb';
import {
  GetPrivacyNoticeResponseSchema,
  PrivacyNoticeSchema
} from '$lib/gen/guildhall/v1/privacy_pb';
import { ProjectSchema } from '$lib/gen/guildhall/v1/project_pb';
import {
  ArchiveLayout,
  ArchiveProjectPushSchema,
  ArchiveRemoteSchema,
  ArchiveRemoteStatus
} from '$lib/gen/guildhall/v1/storage_pb';
import {
  DrilldownDaySchema,
  TeamMemberTodaySchema,
  TeamProjectTodaySchema
} from '$lib/gen/guildhall/v1/team_pb';
import { localeStore } from '$lib/l10n';
import {
  clearPendingDeepLink,
  parseDeepLink,
  resolvePostAuthHref,
  savePendingDeepLink,
  type StorageLike
} from '$lib/net';

import AnalyticsPage from './AnalyticsPage.svelte';
import AutomationBuilderPage from './AutomationBuilderPage.svelte';
import AutomationsPage from './AutomationsPage.svelte';
import DailyLogPage from './DailyLogPage.svelte';
import LedgerPage from './LedgerPage.svelte';
import LibraryPage from './LibraryPage.svelte';
import MorningBriefPage from './MorningBriefPage.svelte';
import StageArchivePage from './StageArchivePage.svelte';
import TeamDashboardPage from './TeamDashboardPage.svelte';
import { p2p3Copy } from './copyP2P3';

let host: HTMLDivElement | null = null;

function mountHost(): HTMLDivElement {
  host = document.createElement('div');
  host.style.width = '390px';
  host.style.height = '844px';
  document.body.appendChild(host);
  return host;
}

function makeMemoryStorage(): StorageLike {
  const map = new Map<string, string>();
  return {
    getItem: (k) => map.get(k) ?? null,
    setItem: (k, v) => {
      map.set(k, v);
    },
    removeItem: (k) => {
      map.delete(k);
    }
  };
}

/** Verify Level-R desktop continuation banner and zero enabled write/mutation controls. */
function assertReadOnlyDesktopPage(container: HTMLElement, locale: 'en' | 'zh-Hans'): void {
  const banner = container.querySelector('[data-testid="continue-desktop-banner"]');
  expect(banner).not.toBeNull();
  const expectedText = locale === 'en' ? 'Continue in the desktop app' : '请在桌面端继续';
  expect(banner?.textContent).toContain(expectedText);

  const forbiddenMutationLabels = [
    'publish',
    'save draft',
    'test run',
    'pause',
    'resume',
    'close stage',
    'reopen stage',
    'upload document',
    'waive',
    'export to feishu',
    'delete',
    'new automation',
    '发布',
    '保存草稿',
    '暂停',
    '关闭阶段',
    '删除'
  ];

  const enabledButtons = Array.from(container.querySelectorAll('button')).filter(
    (b) => !(b as HTMLButtonElement).disabled && b.getAttribute('role') !== 'tab'
  );
  for (const btn of enabledButtons) {
    const text = (btn.textContent || '').trim().toLowerCase();
    for (const forbidden of forbiddenMutationLabels) {
      expect(text).not.toContain(forbidden);
    }
  }
}

afterEach(() => {
  if (host) {
    host.remove();
    host = null;
  }
  localeStore.set('en');
  clearPendingDeepLink();
});

describe('WP-222 P21 Feishu Brief Card & Phase 2/3 Deep Links', () => {
  it('routes Feishu morning brief card URLs to P23 /brief/<date> and preserves across sign-in', () => {
    const store = makeMemoryStorage();

    // Exact URL emitted by backend/internal/feishu/cards.go: links.multiURL("brief/"+d.Date, "app/brief/"+d.Date)
    const h5Card = parseDeepLink('https://hub.tailnet.ts.net/app/brief/2026-12-15', '/app');
    expect(h5Card.matched).toBe(true);
    expect(h5Card.target).toEqual({ kind: 'brief', date: '2026-12-15' });
    expect(h5Card.routePath).toBe('/brief/2026-12-15');
    expect(h5Card.href).toBe('/app/brief/2026-12-15');
    expect(h5Card.desktopUrl).toBe('guildhall://brief/2026-12-15');

    const nativeCard = parseDeepLink('guildhall://brief/2026-12-15', '/app');
    expect(nativeCard.matched).toBe(true);
    expect(nativeCard.routePath).toBe('/brief/2026-12-15');

    const queryBrief = parseDeepLink('/app/?brief=2026-12-15', '/app');
    expect(queryBrief.matched).toBe(true);
    expect(queryBrief.routePath).toBe('/brief/2026-12-15');

    // Persists through P01 Sign-in and Privacy Notice Gate
    savePendingDeepLink('https://hub.tailnet.ts.net/app/brief/2026-12-15', {
      basePath: '/app',
      storage: store
    });
    expect(resolvePostAuthHref({ basePath: '/app', storage: store })).toBe('/app/brief/2026-12-15');
  });

  it('routes all WP-222 and WP-309 deep links cleanly', () => {
    expect(parseDeepLink('/daily?date=2026-12-15').routePath).toBe('/daily-log?date=2026-12-15');
    expect(parseDeepLink('guildhall://analytics').routePath).toBe('/analytics');
    expect(parseDeepLink('/team?person=mem_alice&date=2026-12-15').routePath).toBe(
      '/team?date=2026-12-15&person=mem_alice'
    );
    expect(parseDeepLink('guildhall://ledger?tab=team').routePath).toBe('/ledger?tab=team');
    expect(parseDeepLink('guildhall://automations').routePath).toBe('/automations');
    expect(parseDeepLink('/automations/aut_01').routePath).toBe('/automations/aut_01');
    expect(parseDeepLink('guildhall://library?q=triage').routePath).toBe('/library?q=triage');
    expect(parseDeepLink('/archive').routePath).toBe('/archive');
    expect(parseDeepLink('guildhall://project/prj_core/archive').routePath).toBe(
      '/projects/prj_core/archive'
    );
  });
});

describe('WP-222 P23 Morning Brief & P25 Daily Updates', () => {
  it('P23 MorningBriefPage opens from Feishu brief card date, renders highlights/blockers/pulse/queue, and runs missed brief now in en & zh-Hans', async () => {
    const target = parseDeepLink('https://hub.tailnet.ts.net/app/brief/2026-12-15', '/app');
    expect(target.target.kind).toBe('brief');
    const briefDate = target.target.kind === 'brief' ? (target.target.date ?? '2026-12-15') : '2026-12-15';

    const readyReport = create(ReportSchema, {
      id: 'rep_brief_ready',
      kind: 'morning_brief',
      scope: 'team',
      date: briefDate,
      state: ReportState.READY,
      runId: 'run_brief_1',
      generatedAt: BigInt(Date.UTC(2026, 11, 15, 0, 30)),
      bodyMarkdown: [
        '### Morning Brief (2026-12-15)',
        '',
        'Steady progress across two shared projects with zero build failures.',
        '',
        '**Highlights**',
        '- Shipped WP-201 morning brief and team dashboard backend',
        '- Merged iOS archive build pipeline improvements',
        '',
        '**Blockers**',
        '- Waiting for Chairman Feishu approval on release red-line',
        '',
        '**Active Threads**',
        '- thr_shared_1: H5 Phase 2 & Phase 3 implementation',
        '',
        '**Upcoming**',
        '- Friday 17:00 weekly summary'
      ].join('\n')
    });

    const missedReport = create(ReportSchema, {
      id: 'rep_brief_missed',
      kind: 'morning_brief',
      scope: 'team',
      date: briefDate,
      state: ReportState.MISSED,
      bodyMarkdown: 'Morning brief missed while the hub was offline. Use Run now to generate.'
    });

    const generateNow = vi.fn(async () => readyReport);

    const el = mountHost();
    const comp = mount(MorningBriefPage, {
      target: el,
      props: {
        initialDate: briefDate,
        initialData: {
          date: briefDate,
          brief: missedReport,
          projects: [
            create(TeamProjectTodaySchema, {
              projectId: 'prj_core',
              name: 'Guild Core',
              turns: 14,
              jobs: 5,
              failedJobs: 0,
              spendMicro: 4_500_000n
            })
          ],
          queueJobs: [
            create(BuildJobSchema, {
              id: 'job_cloud_1',
              title: 'iOS release archive',
              kind: JobKind.PACKAGE,
              state: JobState.RUNNING,
              route: create(RouteSchema, {
                kind: RouteKind.CLOUD,
                cloudRunnerName: 'gha-macos'
              })
            })
          ],
          queueStatus: create(QueueStatusSchema, { paused: false, length: 1 }),
          nodes: [
            create(BuildNodeSchema, {
              id: 'node_1',
              name: "Lin's Mac",
              os: NodeOs.MACOS,
              state: NodeState.ONLINE
            })
          ]
        },
        api: {
          getBrief: async () => missedReport,
          generateNow
        }
      }
    });
    flushSync();

    // Missed brief state renders Run now button
    expect(el.textContent).toContain(`Morning brief · ${briefDate}`);
    const runNowBtn = el.querySelector('[data-testid="brief-run-now-btn"]') as HTMLButtonElement;
    expect(runNowBtn).not.toBeNull();
    expect(runNowBtn.textContent).toContain('Run now');
    expect(el.textContent).toContain('cloud: gha-macos');
    expect(el.textContent).toContain('Guild Core');

    // Click "Run now" -> triggers BriefService.GenerateNow and displays ready sections
    runNowBtn.click();
    await vi.waitFor(() => {
      expect(generateNow).toHaveBeenCalledWith(briefDate);
      expect(el.querySelector('[data-testid="brief-ready-body"]')).not.toBeNull();
    });
    flushSync();

    expect(el.querySelector('[data-testid="brief-highlights-section"]')?.textContent).toContain(
      'Shipped WP-201 morning brief'
    );
    expect(el.querySelector('[data-testid="brief-blockers-section"]')?.textContent).toContain(
      'Waiting for Chairman Feishu approval'
    );

    // Switch to zh-Hans -> verify localized title and headings
    localeStore.set('zh-Hans');
    flushSync();
    expect(el.textContent).toContain(`晨报 · ${briefDate}`);
    expect(el.textContent).toContain('核心要点');
    expect(el.textContent).toContain('阻塞与待关注事项');
    expect(el.textContent).toContain('项目脉搏');

    await unmount(comp);
  });

  it('P25 DailyLogPage supports 08:05 personal daily update draft, inline edit, and Confirm in en & zh-Hans alongside PR test reports', async () => {
    const draft = create(ReportSchema, {
      id: 'rep_du_1',
      kind: 'daily_update',
      scope: 'member:mem_alice',
      date: '2026-12-15',
      state: ReportState.READY,
      bodyMarkdown: '### Daily Summary (2026-12-15)\n\n**Completed**\n- Implemented P23 brief'
    });

    const confirmDailyUpdate = vi.fn(async (reportId: string, bodyMarkdown: string) =>
      create(ReportSchema, {
        ...draft,
        id: reportId,
        bodyMarkdown
      })
    );

    const el = mountHost();
    const comp = mount(DailyLogPage, {
      target: el,
      props: {
        initialData: {
          date: '2026-12-15',
          entries: [
            create(DailyLogEntrySchema, {
              id: 'dl_1',
              projectId: 'prj_core',
              day: '2026-12-15',
              kind: 'pr',
              ref: 'PR #128',
              body: 'Merged H5 routes — tests: 64 passed, 0 failed',
              at: BigInt(Date.UTC(2026, 11, 15, 2, 0))
            })
          ],
          dailyUpdate: { update: draft, confirmed: false }
        },
        api: {
          loadDay: async () => ({ entries: [], summary: '' }),
          confirmDailyUpdate
        }
      }
    });
    flushSync();

    // Draft section and existing P3 PR test report both render
    expect(el.querySelector('[data-testid="daily-update-section"]')).not.toBeNull();
    expect(el.querySelector('[data-testid="daily-update-draft-badge"]')?.textContent).toContain('Draft');
    expect(el.querySelector('[data-testid="pr-test-report-summary"]')?.textContent).toContain('64');

    // Enter inline edit mode, modify text, and click Save & Confirm
    const editBtn = el.querySelector('[data-testid="daily-update-edit-btn"]') as HTMLButtonElement;
    editBtn.click();
    flushSync();

    const editor = el.querySelector('[data-testid="daily-update-editor"]') as HTMLTextAreaElement;
    expect(editor).not.toBeNull();
    editor.value = '**Completed**\n- Implemented P23 brief & P25 confirm flow';
    editor.dispatchEvent(new Event('input', { bubbles: true }));
    flushSync();

    const saveConfirmBtn = el.querySelector(
      '[data-testid="daily-update-save-confirm-btn"]'
    ) as HTMLButtonElement;
    saveConfirmBtn.click();

    await vi.waitFor(() => {
      expect(confirmDailyUpdate).toHaveBeenCalledWith(
        'rep_du_1',
        '**Completed**\n- Implemented P23 brief & P25 confirm flow'
      );
      expect(el.querySelector('[data-testid="daily-update-confirmed-badge"]')).not.toBeNull();
    });
    flushSync();

    expect(el.querySelector('[data-testid="daily-update-confirm-status"]')?.textContent).toContain(
      'Daily update confirmed'
    );

    // Switch to zh-Hans
    localeStore.set('zh-Hans');
    flushSync();
    expect(el.textContent).toContain('个人每日更新');
    expect(el.querySelector('[data-testid="daily-update-confirmed-badge"]')?.textContent).toContain(
      '已确认'
    );

    await unmount(comp);
  });
});

describe('WP-222 P24 Usage Ledger V6 Q17 / WP-185 / R50 Invariants', () => {
  const sampleLedger = create(MemberLedgerSchema, {
    member: create(MemberRefSchema, { memberId: 'mem_alice', name: 'Alice Chen' }),
    totalActiveMinutes: 135,
    totalCostMicro: 3_250_000n,
    days: [
      create(LedgerDaySchema, {
        date: '2026-12-15',
        activeMinutes: 135,
        prompts: 18,
        turns: 22,
        tokensIn: 45_000n,
        tokensOut: 12_000n,
        costMicro: 3_250_000n
      })
    ]
  });

  const samplePrivacyNotice = create(GetPrivacyNoticeResponseSchema, {
    ackedAt: BigInt(Date.UTC(2026, 11, 10)),
    contactAdminName: 'Admin Lin',
    notice: create(PrivacyNoticeSchema, {
      version: 1,
      textEn: 'Guild Hall records only foreground active time inside the app and shared usage.',
      textZh: '百工坊仅记录应用前台活跃时间与共享使用量。',
      publishedAt: BigInt(Date.UTC(2026, 11, 1))
    })
  });

  it('shows permanent What is recorded card, active-time ON by default, Unlimited budget with ZERO budget warnings/banners/wait, and ZERO Q17 banner', async () => {
    const el = mountHost();
    const comp = mount(LedgerPage, {
      target: el,
      props: {
        initialData: {
          myLedger: sampleLedger,
          privacyNotice: samplePrivacyNotice,
          budgets: [] // All null -> Unlimited
        }
      }
    });
    flushSync();

    // Level R banner
    assertReadOnlyDesktopPage(el, 'en');

    // Permanent "What is recorded / never recorded" card
    const card = el.querySelector('[data-testid="what-is-recorded-card"]');
    expect(card).not.toBeNull();
    expect(card?.textContent).toContain('What is recorded / never recorded');

    // Active time ON by default (135 min = 2h 15m)
    expect(el.querySelector('[data-testid="ledger-active-time-value"]')?.textContent).toContain(
      '2h 15m'
    );
    expect(el.querySelector('[data-testid="active-time-disabled-notice"]')).toBeNull();

    // Unlimited budget with ZERO budget.warn / budget.banner / budget.wait strings
    expect(el.querySelector('[data-testid="ledger-budget-value"]')?.textContent?.trim()).toBe(
      'Unlimited'
    );
    const lowerText = (el.textContent || '').toLowerCase();
    expect(lowerText).not.toContain('budget.warn');
    expect(lowerText).not.toContain('budget.banner');
    expect(lowerText).not.toContain('budget.wait');
    expect(lowerText).not.toContain('budget warning');
    expect(lowerText).not.toContain('budget exceeded');
    expect(lowerText).not.toContain('q17');
    expect(lowerText).not.toContain('off by default');

    // Verify zh-Hans
    localeStore.set('zh-Hans');
    flushSync();
    assertReadOnlyDesktopPage(el, 'zh-Hans');
    expect(card?.textContent).toContain('记录哪些内容 / 从不记录哪些内容');
    expect(el.querySelector('[data-testid="ledger-active-time-value"]')?.textContent).toContain(
      '2 小时 15 分钟'
    );
    expect(el.querySelector('[data-testid="ledger-budget-value"]')?.textContent?.trim()).toBe(
      '不限'
    );

    await unmount(comp);
  });

  it('replaces active-time view with "Active time is not recorded on this hub" / "本中枢未记录活跃时间" ONLY when switched off', async () => {
    const el = mountHost();
    const comp = mount(LedgerPage, {
      target: el,
      props: {
        initialData: {
          myLedger: sampleLedger,
          activeTimeEnabled: false,
          privacyNotice: samplePrivacyNotice,
          budgets: []
        }
      }
    });
    flushSync();

    // Card remains permanent
    expect(el.querySelector('[data-testid="what-is-recorded-card"]')).not.toBeNull();
    // Active time replaced with exact disabled string
    expect(el.querySelector('[data-testid="ledger-active-time-value"]')).toBeNull();
    expect(el.querySelector('[data-testid="ledger-day-active-time"]')).toBeNull();
    expect(el.querySelector('[data-testid="active-time-disabled-notice"]')?.textContent).toContain(
      'Active time is not recorded on this hub'
    );
    // Spend & tokens still visible
    expect(el.querySelector('[data-testid="ledger-spend-value"]')?.textContent).toContain('$3.25');

    // zh-Hans exact string
    localeStore.set('zh-Hans');
    flushSync();
    expect(el.querySelector('[data-testid="active-time-disabled-notice"]')?.textContent).toContain(
      '本中枢未记录活跃时间'
    );

    await unmount(comp);
  });
});

describe('WP-222 Read-Only P14 Analytics & P15 Team Dashboard in en & zh-Hans', () => {
  it('P14 AnalyticsPage renders read-only velocity, build queue p50/p95, cloud/node breakdown, and D2 private-thread exclusion', async () => {
    const base = Date.UTC(2026, 11, 15, 2, 0);
    const el = mountHost();
    const comp = mount(AnalyticsPage, {
      target: el,
      props: {
        initialData: {
          date: '2026-12-15',
          projects: [
            create(TeamProjectTodaySchema, {
              projectId: 'prj_core',
              name: 'Guild Core',
              turns: 25,
              jobs: 4,
              failedJobs: 1,
              spendMicro: 6_000_000n
            })
          ],
          members: [
            create(TeamMemberTodaySchema, {
              member: create(MemberRefSchema, { memberId: 'mem_alice', name: 'Alice' }),
              activeMinutes: 90,
              prompts: 10,
              turns: 12,
              jobs: 2
            })
          ],
          jobs: [
            create(BuildJobSchema, {
              id: 'j1',
              state: JobState.SUCCEEDED,
              enqueuedAt: BigInt(base),
              startedAt: BigInt(base + 10_000),
              endedAt: BigInt(base + 40_000),
              route: create(RouteSchema, { kind: RouteKind.HUB })
            }),
            create(BuildJobSchema, {
              id: 'j2',
              state: JobState.SUCCEEDED,
              enqueuedAt: BigInt(base),
              startedAt: BigInt(base + 30_000),
              endedAt: BigInt(base + 90_000),
              route: create(RouteSchema, { kind: RouteKind.CLOUD, cloudRunnerName: 'gha-macos' })
            }),
            create(BuildJobSchema, {
              id: 'j3',
              state: JobState.FAILED,
              enqueuedAt: BigInt(base),
              startedAt: BigInt(base + 120_000),
              endedAt: BigInt(base + 180_000),
              route: create(RouteSchema, { kind: RouteKind.NODE, nodeName: 'Studio M2' })
            })
          ]
        }
      }
    });
    flushSync();

    assertReadOnlyDesktopPage(el, 'en');
    expect(el.querySelector('[data-testid="analytics-d2-badge"]')).not.toBeNull();
    expect(el.querySelector('[data-testid="analytics-total-turns"]')?.textContent).toBe('25');
    expect(el.querySelector('[data-testid="analytics-wait-p50"]')?.textContent).toContain('30s');
    expect(el.querySelector('[data-testid="analytics-wait-p95"]')?.textContent).toContain('2m 0s');
    expect(el.textContent).toContain('cloud: gha-macos');
    expect(el.textContent).toContain('node: Studio M2');

    localeStore.set('zh-Hans');
    flushSync();
    assertReadOnlyDesktopPage(el, 'zh-Hans');
    expect(el.textContent).toContain('项目与组织分析');
    expect(el.textContent).toContain('队列等待 p50');

    await unmount(comp);
  });

  it('P15 TeamDashboardPage renders read-only today view, interactive drilldown, active-time on/off, and zero private threads', async () => {
    const getDrilldown = vi.fn(async () => ({
      days: [
        create(DrilldownDaySchema, {
          date: '2026-12-15',
          activeMinutes: 110,
          prompts: 15,
          turns: 18,
          jobs: 3,
          spendMicro: 2_100_000n
        })
      ],
      threadIds: ['thr_shared_10']
    }));

    const el = mountHost();
    const comp = mount(TeamDashboardPage, {
      target: el,
      props: {
        initialData: {
          date: '2026-12-15',
          activeTimeEnabled: true,
          members: [
            create(TeamMemberTodaySchema, {
              member: create(MemberRefSchema, { memberId: 'mem_alice', name: 'Alice Chen' }),
              activeMinutes: 110,
              prompts: 15,
              turns: 18,
              jobs: 3,
              projectIds: ['prj_core']
            })
          ],
          projects: [
            create(TeamProjectTodaySchema, {
              projectId: 'prj_core',
              name: 'Guild Core',
              turns: 18,
              jobs: 3,
              failedJobs: 0,
              spendMicro: 2_100_000n
            })
          ]
        },
        api: {
          getToday: async () => ({ date: '2026-12-15', members: [], projects: [] }),
          getDrilldown
        }
      }
    });
    flushSync();

    assertReadOnlyDesktopPage(el, 'en');
    expect(el.querySelector('[data-testid="team-member-active-time"]')?.textContent).toContain(
      '1h 50m'
    );

    // Click member Inspect -> calls GetDrilldown and renders daily trend & shared thread link
    const inspectBtn = el.querySelector(
      '[data-testid="team-drilldown-member-btn"]'
    ) as HTMLButtonElement;
    inspectBtn.click();
    await vi.waitFor(() => {
      expect(getDrilldown).toHaveBeenCalledWith({ person: 'mem_alice' });
      expect(el.querySelector('[data-testid="team-drilldown-thread"]')?.textContent).toContain(
        'thr_shared_10'
      );
    });
    flushSync();

    localeStore.set('zh-Hans');
    flushSync();
    assertReadOnlyDesktopPage(el, 'zh-Hans');
    expect(el.textContent).toContain('团队仪表盘');
    await unmount(comp);

    // Verify activeTimeEnabled: false shows disabled notice
    localeStore.set('en');
    const elOff = mountHost();
    const compOff = mount(TeamDashboardPage, {
      target: elOff,
      props: {
        initialData: {
          date: '2026-12-15',
          activeTimeEnabled: false,
          members: [
            create(TeamMemberTodaySchema, {
              member: create(MemberRefSchema, { memberId: 'mem_alice', name: 'Alice Chen' }),
              activeMinutes: 0,
              prompts: 15,
              turns: 18,
              jobs: 3
            })
          ],
          projects: []
        }
      }
    });
    flushSync();
    expect(elOff.querySelector('[data-testid="team-member-active-time"]')).toBeNull();
    expect(elOff.querySelector('[data-testid="team-active-time-disabled"]')?.textContent).toContain(
      'Active time is not recorded on this hub'
    );
    localeStore.set('zh-Hans');
    flushSync();
    expect(elOff.querySelector('[data-testid="team-active-time-disabled"]')?.textContent).toContain(
      '本中枢未记录活跃时间'
    );
    await unmount(compOff);
  });
});

describe('WP-309 H5 Phase 3 Read-Only Pages (P10, P11, P13, P26) in en & zh-Hans', () => {
  const sampleDefJson = JSON.stringify({
    description: 'Nightly PR triage and build verification',
    triggers: [{ kind: 'schedule', cron: '0 9 * * 1-5', timezone: 'Asia/Shanghai' }],
    steps: [
      { id: 's1', name: 'Triage PRs', kind: 'hermes', profile: 'coordinator', prompt: 'Review open PRs' },
      { id: 's2', name: 'Run unit tests', kind: 'build', build_kind: 'test', cmd: 'go test ./...' }
    ],
    tags: ['triage', 'ci']
  });

  it('P10 AutomationsPage renders read-only list with states, owner, trigger, autonomy L0-L2, Unlimited budget, and last runs', async () => {
    const el = mountHost();
    const comp = mount(AutomationsPage, {
      target: el,
      props: {
        initialData: {
          automations: [
            create(AutomationSchema, {
              id: 'aut_1',
              projectId: 'prj_core',
              owner: create(MemberRefSchema, { memberId: 'mem_alice', name: 'Alice Chen' }),
              name: 'Daily PR triage',
              version: 3n,
              autonomy: 'L1',
              state: AutomationState.ACTIVE,
              definitionJson: sampleDefJson,
              lastRunAt: BigInt(Date.UTC(2026, 11, 15, 1, 0))
              // budgetCapMicro intentionally unset -> Unlimited
            }),
            create(AutomationSchema, {
              id: 'aut_2',
              projectId: 'prj_core',
              owner: create(MemberRefSchema, { memberId: 'mem_bob', name: 'Bob Wu' }),
              name: 'Draft release check',
              version: 1n,
              autonomy: 'L0',
              state: AutomationState.DRAFT,
              definitionJson: sampleDefJson
            })
          ],
          recentRunsById: {
            aut_1: [
              create(AutomationRunSchema, {
                id: 'arun_1',
                automationId: 'aut_1',
                version: 3n,
                state: 'completed',
                startedAt: BigInt(Date.UTC(2026, 11, 15, 1, 0)),
                summary: 'Triaged 4 PRs'
              })
            ],
            aut_2: [
              create(AutomationRunSchema, {
                id: 'arun_2',
                automationId: 'aut_2',
                version: 1n,
                state: 'completed',
                test: true,
                startedAt: BigInt(Date.UTC(2026, 11, 15, 2, 0)),
                summary: 'Dry run ok'
              })
            ]
          }
        }
      }
    });
    flushSync();

    assertReadOnlyDesktopPage(el, 'en');
    expect(el.textContent).toContain('Daily PR triage');
    expect(el.textContent).toContain('Alice Chen');
    expect(el.textContent).toContain('schedule · 0 9 * * 1-5');
    expect(el.textContent).toContain('L1 · Branch & PR');
    expect(el.textContent).toContain('Unlimited');
    expect(el.textContent).toContain('Testing'); // aut_2 has a test run -> Testing state
    expect(el.textContent).toContain('Triaged 4 PRs');

    localeStore.set('zh-Hans');
    flushSync();
    assertReadOnlyDesktopPage(el, 'zh-Hans');
    expect(el.textContent).toContain('自动化');
    expect(el.textContent).toContain('不限');
    expect(el.textContent).toContain('测试中');

    await unmount(comp);
  });

  it('P11 AutomationBuilderPage renders read-only step pipeline, trigger config, policy summary, and recent runs', async () => {
    const el = mountHost();
    const comp = mount(AutomationBuilderPage, {
      target: el,
      props: {
        automationId: 'aut_1',
        initialData: {
          automation: create(AutomationSchema, {
            id: 'aut_1',
            projectId: 'prj_core',
            owner: create(MemberRefSchema, { memberId: 'mem_alice', name: 'Alice Chen' }),
            name: 'Daily PR triage',
            version: 3n,
            autonomy: 'L2',
            state: AutomationState.ACTIVE,
            definitionJson: sampleDefJson
          }),
          runs: [
            create(AutomationRunSchema, {
              id: 'arun_1',
              automationId: 'aut_1',
              version: 3n,
              state: 'completed',
              startedAt: BigInt(Date.UTC(2026, 11, 15, 1, 0)),
              endedAt: BigInt(Date.UTC(2026, 11, 15, 1, 2)),
              summary: 'All checks green',
              runId: 'run_99'
            })
          ]
        }
      }
    });
    flushSync();

    assertReadOnlyDesktopPage(el, 'en');
    expect(el.querySelectorAll('[data-testid="builder-step-item"]').length).toBe(2);
    expect(el.querySelector('[data-testid="builder-triggers"]')?.textContent).toContain(
      '0 9 * * 1-5'
    );
    expect(el.querySelector('[data-testid="builder-budget"]')?.textContent?.trim()).toBe(
      'Unlimited'
    );
    expect(el.querySelector('[data-testid="builder-recent-runs"]')?.textContent).toContain(
      'All checks green'
    );

    localeStore.set('zh-Hans');
    flushSync();
    assertReadOnlyDesktopPage(el, 'zh-Hans');
    expect(el.textContent).toContain('步骤流水线');
    expect(el.textContent).toContain('触发配置');

    await unmount(comp);
  });

  it('P13 LibraryPage renders read-only prompt & workflow templates, tag/search filters, and P12 prompt statistics', async () => {
    const el = mountHost();
    const comp = mount(LibraryPage, {
      target: el,
      props: {
        initialData: {
          prompts: [
            create(PromptItemSchema, {
              id: 'prm_1',
              projectId: 'prj_core',
              messageId: '',
              text: JSON.stringify({
                kind: 'prompt',
                name: 'Security PR checklist',
                description: 'Verify RBAC and D2 isolation before merge',
                body: 'Inspect {{branch}} for D2 private-thread leaks.',
                tags: ['security', 'review'],
                variables: ['branch'],
                version: 2
              }),
              starredBy: ['mem_alice', 'mem_bob'],
              reuseCount: 10,
              successCount: 9
            })
          ],
          workflowTemplates: [
            create(AutomationTemplateSchema, {
              id: 'tpl_wf_1',
              nameKey: 'Release checklist workflow',
              descriptionKey: 'Build, test, and draft release notes',
              definitionJson: sampleDefJson
            })
          ],
          agents: [
            create(AgentProfileSchema, {
              id: 'ag_1',
              name: 'Hermes Coordinator',
              backend: 'hermes',
              role: 'coordinator',
              available: true
            })
          ],
          skills: [
            create(SkillSchema, {
              id: 'sk_1',
              name: 'swift-build',
              description: 'Build and archive Apple targets',
              source: 'repo'
            })
          ],
          promptStatsById: {
            prm_1: create(GetPromptStatsResponseSchema, {
              successRate: 0.9,
              recentThreadIds: ['thr_shared_77']
            })
          }
        }
      }
    });
    flushSync();

    assertReadOnlyDesktopPage(el, 'en');
    expect(el.querySelector('[data-testid="p12-total-reuses"]')?.textContent).toBe('10');
    expect(el.querySelector('[data-testid="p12-avg-success"]')?.textContent).toBe('90%');
    expect(el.textContent).toContain('Security PR checklist');
    expect(el.textContent).toContain('Release checklist workflow');

    // Expand P12 prompt stats detail
    const statsBtn = el.querySelector('[data-testid="library-prompt-stats-btn"]') as HTMLButtonElement;
    statsBtn.click();
    flushSync();
    expect(el.querySelector('[data-testid="library-prompt-stats-detail"]')?.textContent).toContain(
      'thr_shared_77'
    );

    localeStore.set('zh-Hans');
    flushSync();
    assertReadOnlyDesktopPage(el, 'zh-Hans');
    expect(el.textContent).toContain('P12 提示词统计摘要');

    await unmount(comp);
  });

  it('P26 StageArchivePage renders read-only stages, SHA-256 verification, remote sync status & unconfigured warning, and P6 release notes', async () => {
    const sha64 = 'a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90';
    const stageClosed = create(StageSchema, {
      projectId: 'prj_core',
      stage: 'Release',
      state: StageState.CLOSED,
      closedAt: BigInt(Date.UTC(2026, 11, 14, 10, 0)),
      snapshotId: 'snap_1',
      documents: [
        create(StageDocumentSchema, {
          id: 'doc_1',
          name: 'ReleaseNotes.md',
          required: true,
          blob: create(BlobRefSchema, { sha256: sha64, sizeBytes: 4096n, name: 'ReleaseNotes.md' })
        })
      ]
    });
    const snapshot = create(StageSnapshotSchema, {
      id: 'snap_1',
      projectId: 'prj_core',
      stage: 'Release',
      tar: create(BlobRefSchema, { sha256: sha64, sizeBytes: 524_288n, name: 'Release-snap_1.tar.gz' }),
      at: BigInt(Date.UTC(2026, 11, 14, 10, 0)),
      archiveCommit: '9f8e7d6c5b4a3210fedcba9876543210'
    });
    const releaseNotes = create(ReportSchema, {
      id: 'rep_rn_1',
      kind: 'release_notes',
      scope: 'project:prj_core',
      date: '2026-12-14',
      state: ReportState.READY,
      bodyMarkdown: '### Release v1.4.0\n\n**Highlights**\n- Added H5 Phase 2 and Phase 3 views'
    });

    // 1. With configured archive remote (`last_push_at` + `lag_seconds`)
    const elConfigured = mountHost();
    const compConfigured = mount(StageArchivePage, {
      target: elConfigured,
      props: {
        projectId: 'prj_core',
        initialData: {
          projectId: 'prj_core',
          projects: [create(ProjectSchema, { id: 'prj_core', name: 'Guild Core' })],
          stages: [stageClosed],
          snapshotsById: { snap_1: snapshot },
          archiveRemote: create(ArchiveRemoteSchema, {
            url: 'git@git.internal:guildhall/archive.git',
            layout: ArchiveLayout.SINGLE_REPO,
            status: ArchiveRemoteStatus.OK,
            lastPushAt: BigInt(Date.UTC(2026, 11, 15, 0, 15)),
            lagSeconds: 180n,
            projects: [
              create(ArchiveProjectPushSchema, {
                projectId: 'prj_core',
                projectName: 'Guild Core',
                lastPushedCommit: '9f8e7d6c5b4a3210'
              })
            ]
          }),
          releaseNotes
        }
      }
    });
    flushSync();

    assertReadOnlyDesktopPage(elConfigured, 'en');
    expect(elConfigured.querySelector('[data-testid="snapshot-sha256-verified"]')?.textContent).toContain(
      'SHA-256 verified'
    );
    expect(elConfigured.querySelector('[data-testid="archive-lag-value"]')?.textContent).toContain(
      '3m'
    );
    expect(elConfigured.querySelector('[data-testid="archive-release-notes-body"]')?.textContent).toContain(
      'Added H5 Phase 2 and Phase 3 views'
    );

    localeStore.set('zh-Hans');
    flushSync();
    assertReadOnlyDesktopPage(elConfigured, 'zh-Hans');
    expect(elConfigured.querySelector('[data-testid="snapshot-sha256-verified"]')?.textContent).toContain(
      'SHA-256 已校验'
    );
    await unmount(compConfigured);

    // 2. With NO archive remote configured -> shows "No archive remote configured" / "未配置归档远程库"
    localeStore.set('en');
    const elNoRemote = mountHost();
    const compNoRemote = mount(StageArchivePage, {
      target: elNoRemote,
      props: {
        projectId: 'prj_core',
        initialData: {
          projectId: 'prj_core',
          stages: [stageClosed],
          snapshotsById: { snap_1: snapshot },
          archiveRemote: null,
          releaseNotes: null
        }
      }
    });
    flushSync();

    expect(elNoRemote.querySelector('[data-testid="archive-no-remote-badge"]')?.textContent).toContain(
      'No archive remote configured'
    );
    localeStore.set('zh-Hans');
    flushSync();
    expect(elNoRemote.querySelector('[data-testid="archive-no-remote-badge"]')?.textContent).toContain(
      '未配置归档远程库'
    );
    await unmount(compNoRemote);
  });
});

describe('Dev Plan §14.1 H5/Web Complete Route Matrix & V6 String Hygiene', () => {
  it('every non-TV §14.1 H5/web page (P01–P30) has a SvelteKit route on disk', () => {
    const routesDir = resolvePath(process.cwd(), 'src/routes');
    const requiredRoutes = [
      'signin/+page.svelte', // P01
      '+page.svelte', // P02 Home
      'projects/+page.svelte', // P03 Projects
      'projects/[id]/+page.svelte', // P04 Project overview
      'threads/[id]/+page.svelte', // P05 Thread
      'threads/new/+page.svelte', // P06 New thread
      'runs/[id]/+page.svelte', // P07 Run detail (R)
      'builds/+page.svelte', // P08 Build workspace (R)
      'inbox/+page.svelte', // P09 Inbox
      'automations/+page.svelte', // P10 Automations (R)
      'automations/[id]/+page.svelte', // P11 Automation builder (R)
      'runs/+page.svelte', // P12 Runs history
      'library/+page.svelte', // P13 Library (R)
      'analytics/+page.svelte', // P14 Analytics (R)
      'team/+page.svelte', // P15 Team dashboard & drill-down (R)
      'search/+page.svelte', // P16 Search
      'settings/+page.svelte', // P17 Settings
      'admin/hub/+page.svelte', // P18 Admin · Hub (E)
      'admin/people/+page.svelte', // P19 Admin · People (R)
      'admin/audit/+page.svelte', // P20 Admin · Audit (R)
      'brief/[date]/+page.svelte', // P21 Feishu brief card deep-link target
      'projects/[id]/board/+page.svelte', // P22 Board
      'brief/+page.svelte', // P23 Morning brief
      'ledger/+page.svelte', // P24 Usage ledger (R)
      'daily-log/+page.svelte', // P25 Daily log & updates
      'daily/+page.svelte', // P25 alias
      'archive/+page.svelte', // P26 Stage archive (R)
      'projects/[id]/archive/+page.svelte', // P26 project-scoped stage archive (R)
      'setup/+page.svelte', // P28 First-run setup message
      'backlog/[id]/+page.svelte', // P29 Backlog item
      'notifications/+page.svelte' // P30 Notifications
    ];

    for (const rel of requiredRoutes) {
      expect(existsSync(resolvePath(routesDir, rel)), `missing route ${rel}`).toBe(true);
    }
  });

  it('contains zero hardcoded exclusive-window times (01:00 / 05:00) and zero zh-CN identifiers in WP-222/WP-309 copy', () => {
    const serialized = JSON.stringify(p2p3Copy);
    expect(serialized).not.toContain('01:00');
    expect(serialized).not.toContain('05:00');
    expect(serialized).not.toContain('zh-CN');
    expect(serialized.toLowerCase()).not.toContain('q17');
  });
});
