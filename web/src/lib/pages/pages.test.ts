import { create } from '@bufbuild/protobuf';
import { Code } from '@connectrpc/connect';
import { flushSync, mount, unmount } from 'svelte';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { DeviceSchema } from '$lib/gen/guildhall/v1/auth_pb';
import {
  BacklogItemSchema,
  BoardCardSchema,
  SyncChoice,
  SyncConflictSchema,
  SyncState
} from '$lib/gen/guildhall/v1/backlog_pb';
import {
  BuildJobSchema,
  JobKind,
  JobState,
  ManualWindowSchema,
  RouteKind,
  RouteSchema,
  SignedWithSchema
} from '$lib/gen/guildhall/v1/build_pb';
import { ClientKind, MemberRefSchema, Role } from '$lib/gen/guildhall/v1/common_pb';
import { DailyLogEntrySchema } from '$lib/gen/guildhall/v1/dailylog_pb';
import {
  ClientErrorKind,
  ClientErrorSchema,
  type SubmitCrashReportRequest
} from '$lib/gen/guildhall/v1/diagnostics_pb';
import {
  DegradedKind,
  DegradedReasonSchema,
  HubProfileSchema,
  HubStatusSchema,
  ProfileName,
  WindowState,
  WindowStatusSchema
} from '$lib/gen/guildhall/v1/hubstatus_pb';
import { OwnershipTransferSchema, OwnershipTransferState } from '$lib/gen/guildhall/v1/members_pb';
import {
  NotificationPreferenceSchema,
  NotificationSchema,
  NotificationState
} from '$lib/gen/guildhall/v1/notification_pb';
import {
  GetPrivacyNoticeResponseSchema,
  PrivacyNoticeSchema
} from '$lib/gen/guildhall/v1/privacy_pb';
import {
  GetOverviewResponseSchema,
  ProjectMemberSchema,
  ProjectSchema
} from '$lib/gen/guildhall/v1/project_pb';
import { RunKind, RunSchema, TurnSchema } from '$lib/gen/guildhall/v1/run_pb';
import { SearchHitSchema } from '$lib/gen/guildhall/v1/search_pb';
import {
  CatchUpCardSchema,
  DecisionSchema,
  MessageKind,
  MessageMode,
  MessageSchema,
  MessageState,
  SideEffectAction,
  SideEffectSchema,
  SideEffectState,
  SignOffDecision,
  SignOffRequestSchema,
  SignOffState,
  ThreadSchema,
  ThreadStatus,
  ThreadVisibility
} from '$lib/gen/guildhall/v1/thread_pb';
import { localeStore, type Locale } from '$lib/l10n';
import { createOutboxStore, GuildError } from '$lib/net';
import { H5CrashReporter } from '$lib/net/crashReporter';
import { createHubStatusStore } from '$lib/state';
import { themeStore } from '$lib/tokens';

import BacklogItemPage from './BacklogItemPage.svelte';
import DailyLogPage from './DailyLogPage.svelte';
import HomePage from './HomePage.svelte';
import InboxPage from './InboxPage.svelte';
import NewThreadPage from './NewThreadPage.svelte';
import NotificationsPage from './NotificationsPage.svelte';
import ProjectBoardPage from './ProjectBoardPage.svelte';
import ProjectOverviewPage from './ProjectOverviewPage.svelte';
import ProjectsPage from './ProjectsPage.svelte';
import RunsHistoryPage from './RunsHistoryPage.svelte';
import SearchPage from './SearchPage.svelte';
import SearchPaletteModal from './SearchPaletteModal.svelte';
import SettingsPage from './SettingsPage.svelte';
import ThreadPage from './ThreadPage.svelte';
import type { ThreadTimelineEvent } from './threadTypes';

let host: HTMLDivElement | null = null;

function mountHost(width = 390, height = 844): HTMLDivElement {
  host = document.createElement('div');
  host.style.width = `${width}px`;
  host.style.height = `${height}px`;
  document.body.appendChild(host);
  return host;
}

afterEach(() => {
  if (host) {
    host.remove();
    host = null;
  }
  localeStore.set('en');
  themeStore.set('system');
});

function assertNoApproveButtons(container: HTMLElement): void {
  const buttons = Array.from(container.querySelectorAll('button'));
  for (const btn of buttons) {
    const label = (btn.textContent || '').trim().toLowerCase();
    expect(label).not.toBe('approve');
    expect(label).not.toContain('approve release');
    expect(label).not.toBe('批准');
  }
}

function assertNoHardcodedWindowTimes(container: HTMLElement): void {
  const text = container.textContent || '';
  expect(text).not.toContain('01:00');
  expect(text).not.toContain('05:00');
}

describe('WP-161 P05 Thread 10,000-event DOM budget & ?seq deep-link (Dev Plan §11.7)', () => {
  function makeTenThousandEvents(): ThreadTimelineEvent[] {
    const baseMs = 1797120000000;
    return Array.from({ length: 10_000 }, (_, i) => {
      const seq = i + 1;
      return {
        id: `msg_${seq}`,
        seq,
        kind: 'message' as const,
        at: baseMs + i * 1000,
        message: create(MessageSchema, {
          id: `msg_${seq}`,
          threadId: 'thr_10k',
          seq: BigInt(seq),
          senderId: i % 2 === 0 ? 'mem_alice' : '',
          kind: i % 2 === 0 ? MessageKind.PROMPT : MessageKind.AGENT,
          mode: MessageMode.QUEUE,
          state: MessageState.ANSWERED,
          text: `Timeline event payload #${seq} for virtualization check`,
          createdAt: BigInt(baseMs + i * 1000)
        })
      };
    });
  }

  it('mounts 10,000 events at mobile 390x844 viewport with DOM nodes <= 1,500 and scrolls accurately', () => {
    const thread = create(ThreadSchema, {
      id: 'thr_10k',
      projectId: 'proj_alpha',
      visibility: ThreadVisibility.SHARED,
      title: '10k stress thread',
      status: ThreadStatus.IDLE,
      backendOverride: 'claude_code',
      lastSeq: 10000n
    });
    const events = makeTenThousandEvents();
    const target = mountHost(390, 844);

    const instance = mount(ThreadPage, {
      target,
      props: {
        threadId: 'thr_10k',
        viewportHeight: 500,
        initialData: {
          thread,
          events,
          activeBackend: 'claude_code'
        }
      }
    });
    flushSync();

    const initialNodeCount = target.querySelectorAll('*').length;
    expect(initialNodeCount).toBeLessThanOrEqual(1500);
    // Confirm substantial headroom (O(visible + overscan) rows only).
    expect(initialNodeCount).toBeLessThan(600);
    expect(target.textContent).toContain('Timeline event payload #1 ');
    expect(target.textContent).not.toContain('Timeline event payload #9500 ');

    // Scroll programmatically to seq 5000 -> updates visible slice while keeping DOM bounded.
    expect(instance.scrollToSeq(5000)).toBe(true);
    flushSync();
    const midNodeCount = target.querySelectorAll('*').length;
    expect(midNodeCount).toBeLessThanOrEqual(1500);
    expect(target.textContent).toContain('Timeline event payload #5000 ');
    expect(target.textContent).not.toContain('Timeline event payload #1 ');

    void unmount(instance);
  });

  it('deep-links via ?seq=9500 straight to seq 9500 and highlights it with DOM <= 1,500', async () => {
    const thread = create(ThreadSchema, {
      id: 'thr_10k',
      projectId: 'proj_alpha',
      visibility: ThreadVisibility.SHARED,
      title: 'Deep link thread',
      status: ThreadStatus.IDLE,
      lastSeq: 10000n
    });
    const events = makeTenThousandEvents();
    const target = mountHost(390, 844);

    const instance = mount(ThreadPage, {
      target,
      props: {
        threadId: 'thr_10k',
        initialSeq: 9500,
        viewportHeight: 500,
        initialData: { thread, events }
      }
    });

    await new Promise((r) => setTimeout(r, 0));
    flushSync();

    expect(target.querySelectorAll('*').length).toBeLessThanOrEqual(1500);
    expect(target.textContent).toContain('Timeline event payload #9500 ');
    const highlighted = target.querySelector('[data-seq="9500"][data-highlighted="true"]');
    expect(highlighted).not.toBeNull();

    void unmount(instance);
  });
});

describe('WP-161 P05 Thread composer, queued edit/withdraw, interrupted banner, drawer & wait notices', () => {
  it('handles Queue/Steer toggle, Edit/Withdraw queued messages, Interrupted side-effects, and dynamic wait notices', async () => {
    const sendSpy = vi.fn(async () => undefined);
    const editSpy = vi.fn(async () => undefined);
    const withdrawSpy = vi.fn(async () => undefined);
    const resolveSeSpy = vi.fn(async () => undefined);
    const continueSpy = vi.fn(async () => undefined);
    const restartSpy = vi.fn(async () => undefined);
    const stopSpy = vi.fn(async () => undefined);

    const thread = create(ThreadSchema, {
      id: 'thr_live',
      projectId: 'proj_alpha',
      visibility: ThreadVisibility.SHARED,
      title: 'Release hotfix',
      status: ThreadStatus.INTERRUPTED,
      backendOverride: 'claude_code',
      branch: 'feat/hotfix',
      lastSeq: 4n
    });

    const queuedMsg = create(MessageSchema, {
      id: 'msg_q1',
      threadId: 'thr_live',
      seq: 3n,
      senderId: 'mem_bob',
      kind: MessageKind.PROMPT,
      mode: MessageMode.QUEUE,
      state: MessageState.QUEUED,
      text: 'Original queued prompt'
    });

    const confirmedSe = create(SideEffectSchema, {
      id: 'se_ok',
      kind: 'git.push',
      target: 'origin/feat/hotfix',
      state: SideEffectState.CONFIRMED
    });
    const uncertainSe = create(SideEffectSchema, {
      id: 'se_unc',
      kind: 'github.pr',
      target: 'org/repo#42',
      state: SideEffectState.UNCERTAIN,
      result: 'Hub restarted mid-request'
    });

    const target = mountHost(390, 844);
    const outbox = createOutboxStore({ persist: false });
    const instance = mount(ThreadPage, {
      target,
      props: {
        threadId: 'thr_live',
        outbox,
        initialData: {
          thread,
          activeBackend: 'claude_code',
          runningTurnId: 'turn_1',
          streamingDelta: 'Checking test failure in auth.go…',
          catchUp: create(CatchUpCardSchema, {
            threadId: 'thr_live',
            text: 'Fixed token refresh race; PR open.',
            coversUpToSeq: 4n,
            version: 2n
          }),
          queued: [queuedMsg],
          sideEffects: [confirmedSe, uncertainSe],
          approvals: [
            {
              id: 'ap_red1',
              category: 'red_line_release',
              state: 'waiting',
              summary: 'App Store submission requires Chairman approval',
              feishuUrl: 'https://open.feishu.cn/approval/ap_red1'
            }
          ],
          events: [
            {
              id: 'ev_wait_win',
              seq: 1,
              kind: 'wait',
              wait: { reason: 'heavy_window', start: '02:30', end: '06:15', countdownMs: 1_500_000 }
            },
            {
              id: 'ev_wait_mem',
              seq: 2,
              kind: 'wait',
              wait: { reason: 'memory', minutes: 2 }
            },
            {
              id: 'ev_tool',
              seq: 3,
              kind: 'tool',
              tool: { callId: 'tc_1', tool: 'shell', title: 'go test ./...', state: 'done', outputSummary: 'PASS' }
            },
            {
              id: 'ev_pr',
              seq: 4,
              kind: 'pr_commit',
              prCommit: { id: 'pr_42', title: 'Fix token race', prNumber: 42, sha: 'abcdef123456' }
            }
          ]
        },
        api: {
          sendMessage: sendSpy,
          editQueuedMessage: editSpy,
          withdrawQueuedMessage: withdrawSpy,
          resolveSideEffect: resolveSeSpy,
          continueThread: continueSpy,
          restartThread: restartSpy,
          stopTurn: stopSpy
        }
      }
    });
    flushSync();

    // Coder chip, streaming delta, wait notices with dynamic window end (06:15, never 01:00/05:00)
    expect(target.querySelector('[data-testid="thread-coder-chip"]')?.textContent).toContain('Coder');
    expect(target.querySelector('[data-testid="streaming-delta"]')?.textContent).toContain('Checking test failure');
    expect(target.textContent).toContain('06:15');
    expect(target.textContent).toContain('Hub is short of memory');
    assertNoHardcodedWindowTimes(target);

    // Toggle Catch-up card open
    (target.querySelector('[data-testid="thread-catchup-toggle"]') as HTMLButtonElement).click();
    flushSync();
    expect(target.textContent).toContain('Fixed token refresh race');

    // Interrupted banner: Confirmed & Uncertain side effects + Check / Run again / Discard + Restart & Continue
    expect(target.querySelector('[data-testid="interrupted-confirmed-list"]')?.textContent).toContain('git.push');
    expect(target.querySelector('[data-testid="interrupted-uncertain-list"]')?.textContent).toContain('github.pr');

    // Run again keeps side effect open, then Check done confirms it
    (target.querySelector('[data-testid="se-action-run-again"]') as HTMLButtonElement).click();
    await new Promise((r) => setTimeout(r, 0));
    flushSync();
    expect(resolveSeSpy).toHaveBeenCalledWith('se_unc', SideEffectAction.RUN_AGAIN);

    (target.querySelector('[data-testid="se-action-check"]') as HTMLButtonElement).click();
    await new Promise((r) => setTimeout(r, 0));
    flushSync();
    expect(resolveSeSpy).toHaveBeenCalledWith('se_unc', SideEffectAction.CHECKED_DONE);

    // Click Continue -> resumes thread and dismisses Interrupted banner
    (target.querySelector('[data-testid="interrupted-continue-btn"]') as HTMLButtonElement).click();
    await new Promise((r) => setTimeout(r, 0));
    flushSync();
    expect(continueSpy).toHaveBeenCalledWith('thr_live');
    expect(target.querySelector('[data-testid="thread-interrupted-banner"]')).toBeNull();

    // Queued message Edit & Withdraw
    (target.querySelector('[data-testid="queued-edit-btn"]') as HTMLButtonElement).click();
    flushSync();
    const editInput = target.querySelector('[data-testid="queued-edit-input"]') as HTMLInputElement;
    editInput.value = 'Updated queued prompt';
    editInput.dispatchEvent(new Event('input', { bubbles: true }));
    flushSync();
    (target.querySelector('[data-testid="queued-save-btn"]') as HTMLButtonElement).click();
    await new Promise((r) => setTimeout(r, 0));
    flushSync();
    expect(editSpy).toHaveBeenCalledWith('msg_q1', 'Updated queued prompt');

    (target.querySelector('[data-testid="queued-withdraw-btn"]') as HTMLButtonElement).click();
    await new Promise((r) => setTimeout(r, 0));
    flushSync();
    expect(withdrawSpy).toHaveBeenCalledWith('msg_q1');

    // Composer Steer mode send & Stop turn
    (target.querySelector('[data-testid="composer-mode-steer"]') as HTMLButtonElement).click();
    const input = target.querySelector('[data-testid="composer-input"]') as HTMLTextAreaElement;
    input.value = 'Focus on unit tests first';
    input.dispatchEvent(new Event('input', { bubbles: true }));
    flushSync();
    (target.querySelector('[data-testid="thread-composer"]') as HTMLFormElement).dispatchEvent(
      new Event('submit', { bubbles: true, cancelable: true })
    );
    await new Promise((r) => setTimeout(r, 0));
    expect(sendSpy).toHaveBeenCalledWith(
      expect.objectContaining({
        threadId: 'thr_live',
        text: 'Focus on unit tests first',
        mode: MessageMode.STEER
      })
    );

    (target.querySelector('[data-testid="composer-stop-btn"]') as HTMLButtonElement).click();
    await new Promise((r) => setTimeout(r, 0));
    expect(stopSpy).toHaveBeenCalledWith('thr_live', 'turn_1');

    // Open mobile drawer -> Feishu sync tab has "Open in Feishu" and ZERO Approve button
    (target.querySelector('[data-testid="thread-drawer-toggle"]') as HTMLButtonElement).click();
    flushSync();
    (target.querySelector('[data-testid="drawer-tab-feishu"]') as HTMLButtonElement).click();
    flushSync();
    expect(target.textContent).toContain('Open in Feishu');
    assertNoApproveButtons(target);

    void unmount(instance);
  });

  it('exercises Interrupted banner Discard + Restart and offline outbox queuing', async () => {
    const resolveSeSpy = vi.fn(async () => undefined);
    const restartSpy = vi.fn(async () => undefined);
    const failSendSpy = vi.fn(async () => {
      throw new Error('network down');
    });
    const outbox = createOutboxStore({ persist: false });
    const target = mountHost(390, 844);

    const instance = mount(ThreadPage, {
      target,
      props: {
        threadId: 'thr_offline',
        outbox,
        initialData: {
          thread: create(ThreadSchema, {
            id: 'thr_offline',
            title: 'Offline test thread',
            status: ThreadStatus.INTERRUPTED,
            visibility: ThreadVisibility.SHARED
          }),
          events: [],
          sideEffects: [
            create(SideEffectSchema, {
              id: 'se_disc',
              kind: 'feishu.message',
              target: 'chat_1',
              state: SideEffectState.UNCERTAIN
            })
          ]
        },
        api: {
          resolveSideEffect: resolveSeSpy,
          restartThread: restartSpy,
          sendMessage: failSendSpy
        }
      }
    });
    flushSync();

    // Discard side effect & click Restart
    (target.querySelector('[data-testid="se-action-discard"]') as HTMLButtonElement).click();
    await new Promise((r) => setTimeout(r, 0));
    flushSync();
    expect(resolveSeSpy).toHaveBeenCalledWith('se_disc', SideEffectAction.DISCARD);

    (target.querySelector('[data-testid="interrupted-restart-btn"]') as HTMLButtonElement).click();
    await new Promise((r) => setTimeout(r, 0));
    flushSync();
    expect(restartSpy).toHaveBeenCalledWith('thr_offline');

    // Failed send queues message into offline outbox tray
    const input = target.querySelector('[data-testid="composer-input"]') as HTMLTextAreaElement;
    input.value = 'Draft while offline';
    input.dispatchEvent(new Event('input', { bubbles: true }));
    flushSync();
    (target.querySelector('[data-testid="thread-composer"]') as HTMLFormElement).dispatchEvent(
      new Event('submit', { bubbles: true, cancelable: true })
    );
    await new Promise((r) => setTimeout(r, 0));
    flushSync();

    expect(outbox.listForThread('thr_offline').length).toBe(1);
    expect(target.querySelector('[data-testid="thread-outbox-tray"]')).not.toBeNull();

    void unmount(instance);
  });
});

describe('WP-161 P02 Home "My jobs" strip & dynamic window banner (R48, R14, R6)', () => {
  it('renders dynamic {start}/{end}/{countdown}, manual attribution, routes, nullable ETA, and no Approve button', () => {
    const nowMs = 1797120000000;
    const hub = createHubStatusStore({ clearDebounceMs: 0, now: () => nowMs });
    hub.applyHubStatusProto(
      create(HubStatusSchema, {
        profile: create(HubProfileSchema, {
          name: ProfileName.LEAN,
          displayName: '8 GB baseline'
        }),
        degraded: [
          create(DegradedReasonSchema, { kind: DegradedKind.WINDOW_ACTIVE, since: BigInt(nowMs) })
        ],
        affectsMe: [DegradedKind.WINDOW_ACTIVE],
        window: create(WindowStatusSchema, {
          enabled: true,
          effective: true,
          active: true,
          manual: true,
          manualBy: 'Lin',
          manualAt: BigInt(nowMs - 600_000),
          start: '02:30',
          end: '06:15',
          nextEndAt: BigInt(nowMs + 2_400_000),
          state: WindowState.ACTIVE
        })
      })
    );

    const jobCloud = create(BuildJobSchema, {
      id: 'job_cloud',
      title: 'iOS release build',
      kind: JobKind.PACKAGE,
      state: JobState.QUEUED,
      position: 2,
      etaAt: BigInt(nowMs + 900_000),
      waitingReason: 'heavy_window',
      route: create(RouteSchema, {
        kind: RouteKind.CLOUD,
        cloudRunnerName: 'gha-macos'
      }),
      manualWindow: create(ManualWindowSchema, {
        by: 'mem_lin',
        byName: 'Lin',
        at: BigInt(nowMs - 600_000)
      })
    });

    const jobNode = create(BuildJobSchema, {
      id: 'job_node',
      title: 'Android test suite',
      kind: JobKind.TEST,
      state: JobState.QUEUED,
      position: 3,
      route: create(RouteSchema, {
        kind: RouteKind.NODE,
        nodeName: 'Mac Studio'
      })
    });

    const target = mountHost();
    const instance = mount(HomePage, {
      target,
      props: {
        hubStatus: hub,
        initialData: {
          threads: [
            create(ThreadSchema, {
              id: 'thr_priv',
              title: 'My scratch notes',
              visibility: ThreadVisibility.PRIVATE,
              status: ThreadStatus.IDLE
            })
          ],
          jobs: [jobCloud, jobNode],
          redLineApprovals: [
            {
              id: 'rl_1',
              title: 'Production store release v1.2',
              status: 'Pending Chairman decision',
              feishuUrl: 'https://open.feishu.cn/approval/rl_1'
            }
          ]
        }
      }
    });
    flushSync();

    // Dynamic window end 06:15 and start 02:30 — NEVER hardcoded 01:00/05:00
    expect(target.querySelector('[data-testid="home-window-banner"]')?.textContent).toContain('06:15');
    expect(target.querySelector('[data-testid="home-manual-window"]')?.textContent).toContain('Lin');
    expect(target.textContent).toContain('cloud: gha-macos');
    expect(target.textContent).toContain('node: Mac Studio');
    expect(target.textContent).toContain('Position 2');
    expect(target.textContent).toContain('Position 3');
    expect(target.textContent).toContain('02:30');
    expect(target.querySelector('[data-testid="private-lock-badge"]')).not.toBeNull();
    expect(target.textContent).toContain('Open in Feishu');
    assertNoHardcodedWindowTimes(target);
    assertNoApproveButtons(target);

    void unmount(instance);
    hub.dispose();
  });
});

describe('WP-161 P06 New thread (Shared vs Private notice + Unlimited budget R50)', () => {
  it('shows mandatory bilingual private-thread notice and defaults budget to Unlimited', async () => {
    const createSpy = vi.fn(async (payload) =>
      create(ThreadSchema, {
        id: 'thr_created',
        title: payload.title,
        visibility: payload.visibility
      })
    );
    const target = mountHost();
    const instance = mount(NewThreadPage, {
      target,
      props: {
        projects: [create(ProjectSchema, { id: 'proj_1', name: 'Alpha' })],
        api: { createThread: createSpy },
        onCreated: vi.fn()
      }
    });
    flushSync();

    // Default budget is Unlimited (R50), Private notice hidden while Shared
    expect(target.querySelector('[data-testid="new-thread-budget-display"]')?.textContent).toBe('Unlimited');
    expect(target.querySelector('[data-testid="private-thread-notice"]')).toBeNull();

    // Switch to Private -> shows bilingual private-thread notice
    const privRadio = target.querySelector('[data-testid="visibility-private-option"] input') as HTMLInputElement;
    privRadio.checked = true;
    privRadio.dispatchEvent(new Event('change', { bubbles: true }));
    flushSync();

    expect(target.querySelector('[data-testid="private-thread-notice"]')?.textContent).toContain(
      'Only you can open this private thread.'
    );

    // Check zh-Hans localization of private notice & Unlimited budget
    localeStore.set('zh-Hans');
    flushSync();
    expect(target.querySelector('[data-testid="new-thread-budget-display"]')?.textContent).toBe('不限');
    expect(target.querySelector('[data-testid="private-thread-notice"]')?.textContent).toContain('仅你可以打开');

    // Submit private thread
    const titleInput = target.querySelector('[data-testid="new-thread-title"]') as HTMLInputElement;
    titleInput.value = 'Private investigation';
    titleInput.dispatchEvent(new Event('input', { bubbles: true }));
    flushSync();

    (target.querySelector('[data-testid="new-thread-form"]') as HTMLFormElement).dispatchEvent(
      new Event('submit', { bubbles: true, cancelable: true })
    );
    await new Promise((r) => setTimeout(r, 0));

    expect(createSpy).toHaveBeenCalledWith(
      expect.objectContaining({
        title: 'Private investigation',
        visibility: ThreadVisibility.PRIVATE,
        budgetCapMicro: null
      })
    );

    void unmount(instance);
  });
});

describe('WP-161 P17 Settings V6 Privacy & Diagnostics (WP-185, WP-186) + R39 CrashReporter', () => {
  it('renders privacy notice viewer, toggles me.crash_reports, manages My diagnostics, and gates Signing card', async () => {
    const toggleSpy = vi.fn(async (enabled: boolean) => ({ enabled, adminEnabled: true }));
    const deleteOneSpy = vi.fn(async () => undefined);
    const deleteAllSpy = vi.fn(async () => 1);

    const target = mountHost();
    const instance = mount(SettingsPage, {
      target,
      props: {
        initialData: {
          devices: [
            create(DeviceSchema, {
              id: 'dev_cur',
              deviceName: 'iPhone Feishu H5',
              clientKind: ClientKind.H5,
              appVersion: '1.0.0',
              isCurrent: true
            })
          ],
          privacyNotice: create(GetPrivacyNoticeResponseSchema, {
            notice: create(PrivacyNoticeSchema, {
              version: 3,
              textEn: 'Full English notice v3.',
              textZh: '完整中文隐私说明 v3。',
              publishedAt: 1797120000000n
            }),
            ackedAt: 1797123600000n,
            contactAdminName: 'Taylor'
          }),
          crashReportsEnabled: true,
          crashReportsAdminEnabled: true,
          diagnostics: [
            create(ClientErrorSchema, {
              id: 'err_1',
              platform: ClientKind.H5,
              appVersion: '1.0.0',
              build: '10',
              errorCode: 'TypeError',
              stack: 'at ThreadPage.svelte:42',
              createdAt: 1797125000000n
            }),
            create(ClientErrorSchema, {
              id: 'err_2',
              platform: ClientKind.H5,
              appVersion: '1.0.0',
              build: '10',
              errorCode: 'RangeError',
              stack: 'at WindowedList.svelte:99',
              createdAt: 1797126000000n
            })
          ],
          diagnosticsRetentionDays: 90,
          canViewSigningCard: true,
          signingSummary: {
            windowsProviderLabel: 'Test-signed, internal only'
          }
        },
        api: {
          setMyCrashReporting: toggleSpy,
          deleteMyDiagnostic: deleteOneSpy,
          deleteAllMyDiagnostics: deleteAllSpy
        }
      }
    });
    flushSync();

    // Privacy notice acknowledged badge & full bilingual viewer
    expect(target.querySelector('[data-testid="privacy-acked-badge"]')?.textContent).toContain('3');
    (target.querySelector('[data-testid="toggle-privacy-notice-btn"]') as HTMLButtonElement).click();
    flushSync();
    expect(target.querySelector('[data-testid="privacy-notice-full-body"]')?.textContent).toContain(
      'Full English notice v3.'
    );
    (target.querySelector('[data-testid="toggle-privacy-notice-lang"]') as HTMLButtonElement).click();
    flushSync();
    expect(target.querySelector('[data-testid="privacy-notice-full-body"]')?.textContent).toContain(
      '完整中文隐私说明 v3。'
    );

    // Toggle me.crash_reports OFF -> calls RPC & renders opt-out note
    const crashCheckbox = target.querySelector('[data-testid="crash-reports-toggle"]') as HTMLInputElement;
    expect(crashCheckbox.checked).toBe(true);
    crashCheckbox.checked = false;
    crashCheckbox.dispatchEvent(new Event('change', { bubbles: true }));
    await new Promise((r) => setTimeout(r, 0));
    flushSync();

    expect(toggleSpy).toHaveBeenCalledWith(false);
    expect(target.querySelector('[data-testid="crash-opt-out-note"]')?.textContent).toContain(
      'Nothing is sent from your devices'
    );

    // My diagnostics: delete one + delete all
    const delButtons = target.querySelectorAll('[data-testid="delete-diagnostic-btn"]');
    expect(delButtons.length).toBe(2);
    (delButtons[0] as HTMLButtonElement).click();
    await new Promise((r) => setTimeout(r, 0));
    flushSync();
    expect(deleteOneSpy).toHaveBeenCalledWith('err_1');
    expect(target.querySelectorAll('[data-testid="my-diagnostic-row"]').length).toBe(1);

    (target.querySelector('[data-testid="diagnostics-delete-all-btn"]') as HTMLButtonElement).click();
    flushSync();
    (target.querySelector('[data-testid="diagnostics-confirm-delete-all"]') as HTMLButtonElement).click();
    await new Promise((r) => setTimeout(r, 0));
    flushSync();
    expect(deleteAllSpy).toHaveBeenCalledTimes(1);
    expect(target.querySelectorAll('[data-testid="my-diagnostic-row"]').length).toBe(0);

    // Signing card visible when role-gated true
    expect(target.querySelector('[data-testid="settings-signing-card"]')?.textContent).toContain(
      'Test-signed, internal only'
    );

    void unmount(instance);
  });

  it('H5CrashReporter sends zero requests when member opts out (R39)', async () => {
    const submitSpy = vi.fn(async (_req: SubmitCrashReportRequest) => undefined);
    let memberEnabled = false;
    const reporter = new H5CrashReporter({
      submitFn: submitSpy,
      getPolicy: () => ({ memberEnabled, adminEnabled: true })
    });

    const sentOff = await reporter.capture({
      kind: ClientErrorKind.UNHANDLED_ERROR,
      errorCode: 'TypeError',
      stack: 'at app.js:10?token=secret_should_never_leak'
    });
    expect(sentOff).toBe(false);
    expect(submitSpy).not.toHaveBeenCalled();

    memberEnabled = true;
    const sentOn = await reporter.capture({
      kind: ClientErrorKind.UNHANDLED_ERROR,
      errorCode: 'TypeError',
      stack: 'at app.js:10?token=secret_should_never_leak'
    });
    expect(sentOn).toBe(true);
    expect(submitSpy).toHaveBeenCalledTimes(1);
    expect(submitSpy.mock.calls[0]?.[0]?.stack).not.toContain('secret_should_never_leak');
    reporter.dispose();
  });
});

describe('WP-161 P22 Project board MoveCard, Feishu badges, and side-by-side ResolveSyncConflict', () => {
  it('moves cards with expectedVersion, shows "Changed in Feishu, review", and resolves conflicts (Local / Remote / Custom)', async () => {
    const itemNormal = create(BacklogItemSchema, {
      id: 'bli_1',
      projectId: 'proj_1',
      key: 'GH-101',
      title: 'Implement H5 Home',
      version: 3n,
      syncState: SyncState.SYNCED,
      card: create(BoardCardSchema, { backlogItemId: 'bli_1', column: 'todo', sortKey: 'a', version: 3n })
    });

    const itemConflict = create(BacklogItemSchema, {
      id: 'bli_2',
      projectId: 'proj_1',
      key: 'GH-102',
      title: 'Sync Feishu Base status',
      version: 5n,
      syncState: SyncState.CONFLICT,
      conflicts: [
        create(SyncConflictSchema, {
          field: 'priority',
          baseJson: '"P2"',
          localJson: '"P0"',
          remoteJson: '"P1"'
        })
      ],
      card: create(BoardCardSchema, { backlogItemId: 'bli_2', column: 'in_progress', sortKey: 'b', version: 5n })
    });

    const moveSpy = vi.fn(async ({ id, column, expectedVersion }) =>
      create(BoardCardSchema, {
        backlogItemId: id,
        column,
        sortKey: 'a',
        version: expectedVersion + 1n
      })
    );
    const resolveSpy = vi.fn(async ({ id }) =>
      create(BacklogItemSchema, {
        ...itemConflict,
        id,
        version: 6n,
        syncState: SyncState.SYNCED,
        conflicts: []
      })
    );
    const updateSpy = vi.fn(async ({ id, patchJson }) =>
      create(BacklogItemSchema, {
        ...itemConflict,
        id,
        version: 7n,
        syncState: SyncState.SYNCED,
        fieldsJson: patchJson,
        conflicts: []
      })
    );

    const target = mountHost();
    const instance = mount(ProjectBoardPage, {
      target,
      props: {
        projectId: 'proj_1',
        initialData: { items: [itemNormal, itemConflict] },
        api: {
          listItems: async () => [itemNormal, itemConflict],
          moveCard: moveSpy,
          resolveSyncConflict: resolveSpy,
          updateItem: updateSpy
        }
      }
    });
    flushSync();

    // Move GH-101 from todo -> review with expectedVersion = 3n
    const moveSelect = target.querySelector('[data-testid="move-card-select-bli_1"]') as HTMLSelectElement;
    moveSelect.value = 'review';
    moveSelect.dispatchEvent(new Event('change', { bubbles: true }));
    await new Promise((r) => setTimeout(r, 0));
    flushSync();

    expect(moveSpy).toHaveBeenCalledWith(
      expect.objectContaining({
        id: 'bli_1',
        column: 'review',
        expectedVersion: 3n
      })
    );

    // Check amber "Changed in Feishu, review" & red Conflict badges
    const reviewBtn = target.querySelector('[data-testid="sync-badge-feishu-review"]') as HTMLButtonElement;
    expect(reviewBtn.textContent).toContain('Changed in Feishu, review');
    expect(target.querySelector('[data-testid="sync-badge-conflict"]')).not.toBeNull();

    // Open side-by-side Conflict Resolver modal
    reviewBtn.click();
    flushSync();
    const modal = target.querySelector('[data-testid="conflict-resolver-modal"]');
    expect(modal).not.toBeNull();
    expect(modal?.querySelector('[data-testid="conflict-local-pane"]')?.textContent).toContain('P0');
    expect(modal?.querySelector('[data-testid="conflict-remote-pane"]')?.textContent).toContain('P1');

    // Exercise Custom resolution path (calls ResolveSyncConflict + UpdateItem merge patch)
    (modal?.querySelector('[data-testid="conflict-custom-toggle-btn"]') as HTMLButtonElement).click();
    flushSync();
    const customInput = modal?.querySelector('[data-testid="conflict-custom-input"]') as HTMLInputElement;
    customInput.value = 'P0-urgent';
    customInput.dispatchEvent(new Event('input', { bubbles: true }));
    flushSync();
    (modal?.querySelector('[data-testid="conflict-apply-custom-btn"]') as HTMLButtonElement).click();
    await new Promise((r) => setTimeout(r, 0));
    flushSync();

    expect(resolveSpy).toHaveBeenCalledWith({
      id: 'bli_2',
      field: 'priority',
      choice: SyncChoice.LOCAL
    });
    expect(updateSpy).toHaveBeenCalledWith({
      id: 'bli_2',
      expectedVersion: 6n,
      patchJson: JSON.stringify({ priority: 'P0-urgent' })
    });

    void unmount(instance);
  });
});

describe('WP-161 All 13 H5 routes render cleanly in en and zh-Hans with zero invariants violated', () => {
  const locales: readonly Locale[] = ['en', 'zh-Hans'];

  for (const loc of locales) {
    it(`renders all 13 routes cleanly in ${loc} with zero hardcoded 01:00/05:00 and zero Approve buttons`, async () => {
      localeStore.set(loc);

      const sampleProject = create(ProjectSchema, {
        id: 'proj_1',
        name: 'Guild Hall Mobile',
        departmentId: 'dept_eng',
        stage: 'phase-1',
        defaultBackend: 'claude_code',
        repositoryIds: ['CodeByVoid/guildhall']
      });
      const sampleThread = create(ThreadSchema, {
        id: 'thr_1',
        projectId: 'proj_1',
        title: 'Build H5 client',
        visibility: ThreadVisibility.SHARED,
        status: ThreadStatus.RUNNING,
        branch: 'wp/161-h5-pages'
      });
      const sampleJob = create(BuildJobSchema, {
        id: 'job_win',
        projectId: 'proj_1',
        threadId: 'thr_1',
        title: 'Windows MSIX package',
        state: JobState.SUCCEEDED,
        initiatorId: 'mem_lin',
        route: create(RouteSchema, { kind: RouteKind.CLOUD, cloudRunnerName: 'gha-win' }),
        signedWith: create(SignedWithSchema, { label: 'unsigned', method: 'none' })
      });
      const sampleItem = create(BacklogItemSchema, {
        id: 'bli_1',
        projectId: 'proj_1',
        key: 'GH-161',
        title: 'H5 full pages',
        version: 2n,
        fieldsJson: JSON.stringify({ priority: 'P1', assignee: 'Lin' }),
        syncState: SyncState.SYNCED,
        card: create(BoardCardSchema, { backlogItemId: 'bli_1', column: 'in_progress', sortKey: 'a', version: 2n })
      });

      const mounts: Array<{ name: string; mountFn: (target: HTMLElement) => Record<string, unknown> }> = [
        {
          name: 'P02 Home',
          mountFn: (target) =>
            mount(HomePage, { target, props: { initialData: { threads: [sampleThread], jobs: [sampleJob] } } })
        },
        {
          name: 'P03 Projects',
          mountFn: (target) =>
            mount(ProjectsPage, { target, props: { initialData: { projects: [sampleProject] } } })
        },
        {
          name: 'P04 Project overview',
          mountFn: (target) =>
            mount(ProjectOverviewPage, {
              target,
              props: {
                projectId: 'proj_1',
                initialData: {
                  overview: create(GetOverviewResponseSchema, {
                    project: sampleProject,
                    openThreads: 3,
                    queuedJobs: 1,
                    openBacklogItems: 5,
                    spendMicro: 12_500_000n,
                    members: [
                      create(ProjectMemberSchema, {
                        member: create(MemberRefSchema, { memberId: 'mem_1', name: 'Lin' }),
                        roles: [Role.DEVELOPER]
                      })
                    ]
                  }),
                  threads: [sampleThread],
                  builds: [sampleJob]
                }
              }
            })
        },
        {
          name: 'P05 Thread',
          mountFn: (target) =>
            mount(ThreadPage, {
              target,
              props: {
                threadId: 'thr_1',
                initialData: {
                  thread: sampleThread,
                  events: [
                    {
                      id: 'm1',
                      seq: 1,
                      kind: 'message',
                      message: create(MessageSchema, { id: 'm1', seq: 1n, text: 'Hello H5', kind: MessageKind.PROMPT })
                    }
                  ]
                }
              }
            })
        },
        {
          name: 'P06 New thread',
          mountFn: (target) =>
            mount(NewThreadPage, { target, props: { projects: [sampleProject] } })
        },
        {
          name: 'P09 Inbox',
          mountFn: (target) =>
            mount(InboxPage, {
              target,
              props: {
                initialData: {
                  notifications: [
                    create(NotificationSchema, {
                      id: 'n_1',
                      kind: 'handover_item',
                      state: NotificationState.UNREAD,
                      at: 1797120000000n,
                      params: { summary: 'Handover build node ownership' }
                    })
                  ],
                  approvals: [
                    {
                      id: 'ap_1',
                      title: 'Release v1.0 to App Store',
                      category: 'red_line',
                      state: 'waiting',
                      feishuUrl: 'https://open.feishu.cn/approval/ap_1'
                    }
                  ],
                  signoffs: [
                    create(SignOffRequestSchema, {
                      requestId: 'so_1',
                      appKey: 'guildhall-ios',
                      version: '1.0.0',
                      buildNumber: 42n,
                      state: SignOffState.PENDING
                    })
                  ],
                  pendingTransfer: create(OwnershipTransferSchema, {
                    id: 'tr_1',
                    from: create(MemberRefSchema, { memberId: 'mem_0', name: 'Founder' }),
                    to: create(MemberRefSchema, { memberId: 'mem_1', name: 'Lin' }),
                    expiresAt: BigInt(Date.now() + 12 * 3_600_000),
                    state: OwnershipTransferState.PENDING
                  })
                }
              }
            })
        },
        {
          name: 'P12 Runs history',
          mountFn: (target) =>
            mount(RunsHistoryPage, {
              target,
              props: {
                initialData: {
                  runs: [
                    create(RunSchema, {
                      id: 'run_1',
                      kind: RunKind.TURN,
                      projectId: 'proj_1',
                      threadId: 'thr_1',
                      initiatorId: 'mem_lin',
                      state: 'completed',
                      summary: 'Implemented P02-P30 routes',
                      startedAt: 1797120000000n,
                      endedAt: 1797120090000n,
                      turn: create(TurnSchema, { backend: 'claude_code' })
                    })
                  ],
                  jobs: [sampleJob]
                }
              }
            })
        },
        {
          name: 'P16 Search & command palette',
          mountFn: (target) =>
            mount(SearchPage, {
              target,
              props: {
                initialData: {
                  hits: [
                    create(SearchHitSchema, {
                      kind: 'thread',
                      id: 'thr_1',
                      title: 'Build H5 client',
                      snippet: 'All 13 responsive routes'
                    })
                  ]
                }
              }
            })
        },
        {
          name: 'P17 Settings',
          mountFn: (target) =>
            mount(SettingsPage, {
              target,
              props: {
                initialData: {
                  devices: [],
                  privacyNotice: null,
                  crashReportsEnabled: true,
                  crashReportsAdminEnabled: true,
                  diagnostics: []
                }
              }
            })
        },
        {
          name: 'P22 Project board',
          mountFn: (target) =>
            mount(ProjectBoardPage, {
              target,
              props: { projectId: 'proj_1', initialData: { items: [sampleItem] } }
            })
        },
        {
          name: 'P25 Daily log',
          mountFn: (target) =>
            mount(DailyLogPage, {
              target,
              props: {
                initialData: {
                  date: '2026-12-13',
                  summary: 'Shipped H5 full pages and virtualized timeline.',
                  projects: [sampleProject],
                  entries: [
                    create(DailyLogEntrySchema, {
                      id: 'dl_1',
                      projectId: 'proj_1',
                      day: '2026-12-13',
                      kind: 'pr',
                      ref: 'PR #161',
                      body: 'PR #161 merged — tests: 54 passed, 0 failed',
                      at: 1797120000000n
                    })
                  ]
                }
              }
            })
        },
        {
          name: 'P29 Backlog item',
          mountFn: (target) =>
            mount(BacklogItemPage, {
              target,
              props: {
                itemId: 'bli_1',
                initialData: {
                  item: sampleItem,
                  linked: [{ id: 'thr_1', kind: 'thread', title: 'Build H5 client', href: '/threads/thr_1' }]
                }
              }
            })
        },
        {
          name: 'P30 Notifications',
          mountFn: (target) =>
            mount(NotificationsPage, {
              target,
              props: {
                initialData: {
                  notifications: [
                    create(NotificationSchema, {
                      id: 'n_1',
                      kind: 'tag',
                      state: NotificationState.HELD,
                      at: 1797120000000n,
                      params: { summary: 'Mentioned in Build H5 client' }
                    })
                  ],
                  preferences: [
                    create(NotificationPreferenceSchema, { kind: 'tag', feishu: true, push: true, inApp: true })
                  ],
                  focusUntil: Date.now() + 3_600_000
                }
              }
            })
        }
      ];

      expect(mounts.length).toBe(13);

      for (const entry of mounts) {
        const target = mountHost();
        const instance = entry.mountFn(target);
        flushSync();
        expect(target.textContent?.trim().length, `${entry.name} (${loc})`).toBeGreaterThan(0);
        assertNoHardcodedWindowTimes(target);
        assertNoApproveButtons(target);
        void unmount(instance);
        target.remove();
        host = null;
      }
    });
  }
});

describe('WP-161 P25 PR test report, P29 version conflict, P30 focus-hold, P12 Windows label, P16 modal', () => {
  it('renders P3 PR test report summary on P25 Daily log', () => {
    const target = mountHost();
    const instance = mount(DailyLogPage, {
      target,
      props: {
        initialData: {
          date: '2026-12-13',
          entries: [
            create(DailyLogEntrySchema, {
              id: 'dl_pr',
              projectId: 'proj_1',
              kind: 'pr',
              ref: 'PR #99',
              body: 'Merged H5 suite — 128 passed, 0 failed',
              at: 1797120000000n
            })
          ]
        }
      }
    });
    flushSync();

    const summary = target.querySelector('[data-testid="pr-test-report-summary"]');
    expect(summary?.textContent).toContain('128 passed');
    expect(summary?.textContent).toContain('0 failed');
    void unmount(instance);
  });

  it('handles expected_version conflict on P29 BacklogItemPage', async () => {
    const item = create(BacklogItemSchema, {
      id: 'bli_9',
      projectId: 'proj_1',
      key: 'GH-9',
      title: 'Initial title',
      version: 4n,
      fieldsJson: '{}'
    });
    const updateSpy = vi.fn(async () => {
      throw new GuildError({
        code: Code.Aborted,
        reason: 'version_conflict',
        rawReason: 'version_conflict',
        message: 'conflict'
      });
    });

    const target = mountHost();
    const instance = mount(BacklogItemPage, {
      target,
      props: {
        itemId: 'bli_9',
        initialData: { item },
        api: {
          getItem: async () => item,
          updateItem: updateSpy
        }
      }
    });
    flushSync();

    (target.querySelector('[data-testid="backlog-editor-form"]') as HTMLFormElement).dispatchEvent(
      new Event('submit', { bubbles: true, cancelable: true })
    );
    await new Promise((r) => setTimeout(r, 0));
    flushSync();

    expect(updateSpy).toHaveBeenCalledWith(expect.objectContaining({ expectedVersion: 4n }));
    expect(target.querySelector('[data-testid="backlog-error-banner"]')?.textContent).toContain(
      'Someone else updated this item'
    );
    void unmount(instance);
  });

  it('sets and clears focus_until and saves preferences on P30 NotificationsPage', async () => {
    const focusSpy = vi.fn(async () => undefined);
    const prefsSpy = vi.fn(async () => undefined);

    const target = mountHost();
    const instance = mount(NotificationsPage, {
      target,
      props: {
        initialData: { notifications: [], preferences: [], focusUntil: 0 },
        api: { updateFocusUntil: focusSpy, updatePreferences: prefsSpy }
      }
    });
    flushSync();

    (target.querySelector('[data-testid="focus-30m-btn"]') as HTMLButtonElement).click();
    await new Promise((r) => setTimeout(r, 0));
    flushSync();
    expect(focusSpy).toHaveBeenCalledTimes(1);
    expect(target.querySelector('[data-testid="focus-active-badge"]')).not.toBeNull();

    (target.querySelector('[data-testid="focus-clear-btn"]') as HTMLButtonElement).click();
    await new Promise((r) => setTimeout(r, 0));
    flushSync();
    expect(focusSpy).toHaveBeenLastCalledWith(0);

    (target.querySelector('[data-testid="notif-save-prefs-btn"]') as HTMLButtonElement).click();
    await new Promise((r) => setTimeout(r, 0));
    expect(prefsSpy).toHaveBeenCalledTimes(1);

    void unmount(instance);
  });

  it('shows V6 Windows Unsigned & Test-signed labels on P12 RunsHistoryPage', () => {
    const target = mountHost();
    const instance = mount(RunsHistoryPage, {
      target,
      props: {
        initialData: {
          runs: [],
          jobs: [
            create(BuildJobSchema, {
              id: 'j_u',
              title: 'Win Unsigned',
              state: JobState.SUCCEEDED,
              signedWith: create(SignedWithSchema, { label: 'unsigned' })
            }),
            create(BuildJobSchema, {
              id: 'j_t',
              title: 'Win Test Signed',
              state: JobState.SUCCEEDED,
              signedWith: create(SignedWithSchema, { label: 'test_signed' })
            })
          ]
        }
      }
    });
    flushSync();

    expect(target.textContent).toContain('Unsigned');
    expect(target.textContent).toContain('Test-signed, internal only');
    void unmount(instance);
  });

  it('closes SearchPaletteModal on Escape key', () => {
    const onClose = vi.fn();
    const target = mountHost();
    const instance = mount(SearchPaletteModal, {
      target,
      props: { onClose }
    });
    flushSync();

    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }));
    expect(onClose).toHaveBeenCalledTimes(1);
    void unmount(instance);
  });

  it('invokes SignOffRelease and AcceptOwnershipTransfer on P09 InboxPage without any Approve button', async () => {
    const signOffSpy = vi.fn(async () => undefined);
    const acceptTransferSpy = vi.fn(async () => undefined);

    const target = mountHost();
    const instance = mount(InboxPage, {
      target,
      props: {
        initialData: {
          notifications: [],
          approvals: [
            {
              id: 'ap_rl',
              title: 'Store red line',
              category: 'red_line',
              state: 'waiting',
              feishuUrl: 'https://open.feishu.cn/approval/ap_rl'
            }
          ],
          signoffs: [
            create(SignOffRequestSchema, {
              requestId: 'so_99',
              appKey: 'guildhall-mac',
              version: '1.1.0',
              buildNumber: 99n,
              state: SignOffState.PENDING
            })
          ],
          pendingTransfer: create(OwnershipTransferSchema, {
            id: 'tr_99',
            from: create(MemberRefSchema, { memberId: 'mem_a', name: 'Alice' }),
            to: create(MemberRefSchema, { memberId: 'mem_b', name: 'Bob' }),
            expiresAt: BigInt(Date.now() + 8 * 3_600_000),
            state: OwnershipTransferState.PENDING
          })
        },
        api: {
          signOffRelease: signOffSpy,
          acceptOwnershipTransfer: acceptTransferSpy
        }
      }
    });
    flushSync();

    assertNoApproveButtons(target);
    expect(target.querySelector('[data-testid="open-in-feishu-link"]')?.textContent).toContain(
      'Open in Feishu'
    );

    const signOffBtn = Array.from(target.querySelectorAll('button')).find((b) =>
      b.textContent?.includes('Sign off release')
    );
    expect(signOffBtn).toBeDefined();
    signOffBtn?.click();
    await new Promise((r) => setTimeout(r, 0));
    expect(signOffSpy).toHaveBeenCalledWith('so_99', SignOffDecision.SIGN_OFF);

    (target.querySelector('[data-testid="inbox-accept-transfer-btn"]') as HTMLButtonElement).click();
    await new Promise((r) => setTimeout(r, 0));
    expect(acceptTransferSpy).toHaveBeenCalledWith('tr_99');

    void unmount(instance);
  });
});
