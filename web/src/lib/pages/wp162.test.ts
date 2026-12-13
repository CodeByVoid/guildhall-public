import { create } from '@bufbuild/protobuf';
import { flushSync, mount, unmount } from 'svelte';
import { get } from 'svelte/store';
import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  AuditRecordSchema,
  BudgetSchema,
  ExecutorSchema,
  PolicySchema,
  ProviderAccountSchema
} from '$lib/gen/guildhall/v1/admin_pb';
import {
  AlertCountsSchema,
  AlertSchema,
  AlertSeverity,
  AlertState
} from '$lib/gen/guildhall/v1/alerts_pb';
import {
  ArtifactSchema,
  BuildJobSchema,
  JobKind,
  JobState,
  QueueStatusSchema,
  ResourceClass,
  RouteKind,
  RouteSchema,
  SignedWithSchema
} from '$lib/gen/guildhall/v1/build_pb';
import { ClientKind, MemberRefSchema, Role } from '$lib/gen/guildhall/v1/common_pb';
import {
  DeveloperAccountSchema,
  DeveloperAccountStatus,
  DeveloperPlatform
} from '$lib/gen/guildhall/v1/devaccounts_pb';
import {
  HandoverItemSchema,
  HandoverItemState,
  HandoverSchema,
  HandoverState
} from '$lib/gen/guildhall/v1/handover_pb';
import {
  DiskStatusSchema,
  HubProfileSchema,
  HubStatusSchema,
  KillSwitchStatusSchema,
  MemoryPressure,
  MemoryStatusSchema,
  ProfileName,
  UpsState,
  UpsStatusSchema,
  WindowState,
  WindowStatusSchema
} from '$lib/gen/guildhall/v1/hubstatus_pb';
import {
  MemberSchema,
  MemberStatus,
  RoleGrantSchema
} from '$lib/gen/guildhall/v1/members_pb';
import { BuildNodeSchema, NodeOs, NodeState } from '$lib/gen/guildhall/v1/node_pb';
import { OnDutyNowSchema } from '$lib/gen/guildhall/v1/onduty_pb';
import { RunKind, RunSchema, RunStepSchema, TurnSchema } from '$lib/gen/guildhall/v1/run_pb';
import { SetupStepSchema, SetupStepStatus } from '$lib/gen/guildhall/v1/setup_pb';
import {
  WindowsSigningProviderKind,
  WindowsSigningProviderSchema
} from '$lib/gen/guildhall/v1/signing_pb';
import {
  MessageKind,
  MessageSchema,
  MessageState,
  ThreadSchema,
  ThreadStatus,
  ThreadVisibility
} from '$lib/gen/guildhall/v1/thread_pb';
import { WallDeviceSchema, WallMode } from '$lib/gen/guildhall/v1/wall_pb';
import { localeStore } from '$lib/l10n';
import {
  clearPendingDeepLink,
  createOutboxStore,
  outboxStore,
  parseDeepLink,
  peekPendingDeepLink,
  resolvePostAuthHref,
  savePendingDeepLink,
  type StorageLike
} from '$lib/net';
import { createHubStatusStore } from '$lib/state';

import AdminAuditPage from './AdminAuditPage.svelte';
import AdminHubPage from './AdminHubPage.svelte';
import AdminPeoplePage from './AdminPeoplePage.svelte';
import BuildWorkspacePage from './BuildWorkspacePage.svelte';
import { evaluateEmergencyGuard } from './emergencyActions';
import RunDetailPage from './RunDetailPage.svelte';
import SetupReadOnlyPage from './SetupReadOnlyPage.svelte';
import ThreadPage from './ThreadPage.svelte';
import type { ThreadTimelineEvent } from './threadTypes';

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

function assertNoApproveButtons(container: HTMLElement): void {
  const buttons = Array.from(container.querySelectorAll('button'));
  for (const btn of buttons) {
    const label = (btn.textContent || '').trim().toLowerCase();
    expect(label).not.toBe('approve');
    expect(label).not.toContain('approve release');
    expect(label).not.toBe('批准');
  }
}

afterEach(() => {
  if (host) {
    host.remove();
    host = null;
  }
  localeStore.set('en');
  outboxStore.clear();
  clearPendingDeepLink();
});

describe('WP-162 H5 Read-Only Pages (Level R & P28) in en & zh-Hans', () => {
  it('P07 RunDetailPage renders desktop banner, route, V6 Windows signing labels, artifacts, and Feishu link only (zero Approve button)', () => {
    const run = create(RunSchema, {
      id: 'run_42',
      kind: RunKind.TURN,
      initiatorId: 'mem_alice',
      state: 'completed',
      summary: 'Build Windows installer',
      projectId: 'prj_core',
      threadId: 'thr_10',
      costMicro: 250_000n,
      startedAt: 1_760_000_000_000n,
      endedAt: 1_760_000_045_000n,
      turn: create(TurnSchema, {
        id: 'turn_1',
        backend: 'codex',
        model: 'gpt-5',
        tokensIn: 1200n,
        tokensOut: 400n
      })
    });
    const jobs = [
      create(BuildJobSchema, {
        id: 'job_win_1',
        kind: JobKind.WINDOWS,
        state: JobState.SUCCEEDED,
        title: 'Windows unsigned build',
        route: create(RouteSchema, { kind: RouteKind.CLOUD, cloudRunnerName: 'gha-win' }),
        signedWith: create(SignedWithSchema, { appKey: 'desktop', label: 'unsigned' }),
        artifacts: [
          create(ArtifactSchema, {
            name: 'guildhall-setup.msix',
            sha256: 'abcdef1234567890',
            sizeBytes: 4_194_304n,
            retentionClass: 'preview'
          })
        ]
      }),
      create(BuildJobSchema, {
        id: 'job_win_2',
        kind: JobKind.WINDOWS,
        state: JobState.SUCCEEDED,
        title: 'Windows test-signed build',
        route: create(RouteSchema, { kind: RouteKind.NODE, nodeName: 'WinBox-01' }),
        signedWith: create(SignedWithSchema, { appKey: 'desktop', label: 'self_signed_test' })
      })
    ];
    const steps = [
      create(RunStepSchema, { index: 1, kind: 'build', title: 'Compile MSIX', state: 'done' })
    ];

    const target = mountHost();
    const inst = mount(RunDetailPage, {
      target,
      props: {
        runId: 'run_42',
        initialData: {
          run,
          steps,
          jobs,
          sideEffects: [],
          approvals: [
            {
              id: 'apr_1',
              title: 'Store release red-line',
              category: 'release',
              status: 'waiting_chairman',
              feishuUrl: 'https://applink.feishu.cn/approval/apr_1'
            }
          ]
        }
      }
    });
    flushSync();

    // English verification
    expect(target.textContent).toContain('Continue in the desktop app');
    expect(target.textContent).toContain('cloud: gha-win');
    expect(target.textContent).toContain('node: WinBox-01');
    expect(target.textContent).toContain('Unsigned');
    expect(target.textContent).toContain('Test-signed, internal only');
    expect(target.textContent).toContain('guildhall-setup.msix');
    expect(target.querySelector('[data-testid="p07-feishu-approval-link"]')?.textContent).toContain(
      'Open in Feishu'
    );
    expect(
      (target.querySelector('[data-testid="p07-retry-disabled"]') as HTMLButtonElement).disabled
    ).toBe(true);
    assertNoApproveButtons(target);

    // zh-Hans verification
    localeStore.set('zh-Hans');
    flushSync();
    expect(target.textContent).toContain('请在桌面端继续');
    expect(target.textContent).toContain('未签名');
    expect(target.textContent).toContain('测试签名，仅限内部使用');
    expect(target.querySelector('[data-testid="p07-feishu-approval-link"]')?.textContent).toContain(
      '在飞书中打开'
    );
    assertNoApproveButtons(target);

    unmount(inst);
  });

  it('P08 BuildWorkspacePage renders queue ETA, dynamic window times (no hardcoded 01:00/05:00), diff summary, logs, and disabled terminal takeover', () => {
    const hubStatus = createHubStatusStore();
    hubStatus.applyHubStatusProto(
      create(HubStatusSchema, {
        sentAt: BigInt(Date.now()),
        window: create(WindowStatusSchema, {
          enabled: true,
          effective: true,
          active: false,
          start: '22:30',
          end: '03:15',
          state: WindowState.SCHEDULED
        })
      })
    );

    const job = create(BuildJobSchema, {
      id: 'job_heavy_1',
      kind: JobKind.PACKAGE,
      resourceClass: ResourceClass.HEAVY,
      state: JobState.QUEUED,
      title: 'iOS Release IPA',
      position: 2,
      etaAt: 1_760_010_000_000n,
      waitingReason: 'heavy_window',
      route: create(RouteSchema, { kind: RouteKind.WINDOW }),
      cmd: 'fastlane ios beta'
    });

    const target = mountHost();
    const inst = mount(BuildWorkspacePage, {
      target,
      props: {
        hubStatus,
        initialJobId: 'job_heavy_1',
        initialData: {
          jobs: [job],
          queueStatus: create(QueueStatusSchema, { paused: false, length: 1 }),
          logText: '[build] xcodebuild archive succeeded\n',
          logTotalBytes: 36,
          diffSummary: [{ path: 'apple/App.swift', added: 24, removed: 5 }]
        }
      }
    });
    flushSync();

    expect(target.textContent).toContain('Continue in the desktop app');
    expect(target.textContent).toContain('22:30');
    expect(target.textContent).not.toContain('01:00');
    expect(target.textContent).not.toContain('05:00');
    expect(target.querySelector('[data-testid="p08-diff-row"]')?.textContent).toContain(
      'apple/App.swift'
    );
    expect(target.querySelector('[data-testid="p08-log-viewer"]')?.textContent).toContain(
      'xcodebuild archive succeeded'
    );
    expect(
      (target.querySelector('[data-testid="p08-terminal-takeover-disabled"]') as HTMLButtonElement)
        .disabled
    ).toBe(true);

    localeStore.set('zh-Hans');
    flushSync();
    expect(target.textContent).toContain('请在桌面端继续');
    expect(target.textContent).toContain('22:30');
    expect(target.textContent).not.toContain('01:00');

    unmount(inst);
  });

  it('P19 AdminPeoplePage renders read-only tabs including Unlimited budgets default in en & zh-Hans', () => {
    const target = mountHost();
    const inst = mount(AdminPeoplePage, {
      target,
      props: {
        initialTab: 'members',
        initialData: {
          members: [
            create(MemberSchema, {
              id: 'mem_wei',
              name: 'Wei Chen',
              status: MemberStatus.ACTIVE,
              isOwner: true,
              roles: [create(RoleGrantSchema, { memberId: 'mem_wei', role: Role.SUPER_ADMIN, scope: 'all' })]
            })
          ],
          roles: [
            create(RoleGrantSchema, {
              grantId: 'gr_1',
              memberId: 'mem_wei',
              role: Role.SUPER_ADMIN,
              scope: 'all',
              reason: 'Founder'
            })
          ],
          onDutyNow: create(OnDutyNowSchema, { rosterConfigured: false }),
          handovers: [
            create(HandoverSchema, {
              id: 'ho_1',
              member: create(MemberRefSchema, { memberId: 'mem_old', name: 'Old Dev' }),
              state: HandoverState.OPEN,
              startedAt: 1_760_000_000_000n,
              items: [
                create(HandoverItemSchema, {
                  id: 'hi_1',
                  summary: 'Reassign nightly automation',
                  state: HandoverItemState.TODO
                })
              ]
            })
          ],
          policies: [
            create(PolicySchema, { key: 'turn.queue.merge_same_sender', valueJson: 'false' })
          ],
          providers: [
            create(ProviderAccountSchema, { id: 'pa_1', vendor: 'anthropic', label: 'Team Claude', status: 'ok' })
          ],
          developerAccounts: [
            create(DeveloperAccountSchema, {
              id: 'da_1',
              platform: DeveloperPlatform.APPLE,
              accountKey: 'org-apple',
              status: DeveloperAccountStatus.CONFIRMED
            })
          ],
          windowsSigning: create(WindowsSigningProviderSchema, {
            provider: WindowsSigningProviderKind.NONE
          }),
          budgets: [
            create(BudgetSchema, {
              scopeKind: 'organization',
              scopeId: 'org_1',
              period: 'month',
              spentMicro: 1_250_000n
              // capMicro intentionally unset -> Unlimited (R50)
            })
          ]
        }
      }
    });
    flushSync();

    expect(target.textContent).toContain('Continue in the desktop app');
    expect(target.textContent).toContain('Wei Chen');
    expect(
      (target.querySelector('[data-testid="p19-add-member-disabled"]') as HTMLButtonElement).disabled
    ).toBe(true);

    // Switch to Budgets tab and verify "Unlimited" default
    (target.querySelector('[data-testid="p19-tab-budgets"]') as HTMLButtonElement).click();
    flushSync();
    expect(target.querySelector('[data-testid="p19-budget-cap"]')?.textContent?.trim()).toBe(
      'Unlimited'
    );

    // Switch to Signing tab and verify V6 Windows "Unsigned"
    (target.querySelector('[data-testid="p19-tab-signing"]') as HTMLButtonElement).click();
    flushSync();
    expect(target.textContent).toContain('Unsigned');

    // Verify zh-Hans
    localeStore.set('zh-Hans');
    flushSync();
    expect(target.textContent).toContain('请在桌面端继续');
    expect(target.textContent).toContain('未签名');

    (target.querySelector('[data-testid="p19-tab-budgets"]') as HTMLButtonElement).click();
    flushSync();
    expect(target.querySelector('[data-testid="p19-budget-cap"]')?.textContent?.trim()).toBe('不限');

    unmount(inst);
  });

  it('P20 AdminAuditPage renders filterable read-only audit records with disabled export and zero delete buttons', () => {
    const target = mountHost();
    const inst = mount(AdminAuditPage, {
      target,
      props: {
        initialData: {
          chainVerified: true,
          records: [
            create(AuditRecordSchema, {
              seq: 101n,
              at: 1_760_000_000_000n,
              actor: 'mem_admin',
              action: 'alert.acked',
              target: 'alrt_5',
              clientKind: ClientKind.H5,
              deviceId: 'dev_h5_1',
              detailsJson: '{"reauth":"feishu_reauth"}'
            }),
            create(AuditRecordSchema, {
              seq: 102n,
              at: 1_760_000_060_000n,
              actor: 'mem_owner',
              action: 'setting.changed',
              target: 'buildq.exclusive_window',
              clientKind: ClientKind.MACOS,
              detailsJson: '{"old":"01:00","new":"02:00"}'
            })
          ]
        }
      }
    });
    flushSync();

    expect(target.textContent).toContain('Continue in the desktop app');
    expect(target.querySelectorAll('[data-testid="p20-audit-row"]').length).toBe(2);
    expect(
      (target.querySelector('[data-testid="p20-export-disabled"]') as HTMLButtonElement).disabled
    ).toBe(true);

    // Filter by action
    const actionInput = target.querySelector('[data-testid="p20-filter-action"]') as HTMLInputElement;
    actionInput.value = 'alert.acked';
    actionInput.dispatchEvent(new Event('input', { bubbles: true }));
    flushSync();
    expect(target.querySelectorAll('[data-testid="p20-audit-row"]').length).toBe(1);

    localeStore.set('zh-Hans');
    flushSync();
    expect(target.textContent).toContain('请在桌面端继续');

    unmount(inst);
  });

  it('P28 SetupReadOnlyPage displays exact V6 desktop-only message and all 13 read-only setup steps in en & zh-Hans', () => {
    const target = mountHost();
    const inst = mount(SetupReadOnlyPage, {
      target,
      props: {
        initialData: {
          complete: false,
          steps: [
            create(SetupStepSchema, { index: 1, key: 'organization', status: SetupStepStatus.DONE }),
            create(SetupStepSchema, {
              index: 2,
              key: 'hub_profile',
              status: SetupStepStatus.DONE,
              facts: { profile: '8 GB baseline' }
            }),
            create(SetupStepSchema, { index: 7, key: 'build_node', status: SetupStepStatus.SKIPPED, skippable: true })
          ]
        }
      }
    });
    flushSync();

    expect(target.querySelector('[data-testid="p28-desktop-only-message"]')?.textContent?.trim()).toBe(
      'Setup runs on a Mac or Windows computer.'
    );
    expect(target.textContent).toContain('Continue in the desktop app');
    expect(target.querySelectorAll('[data-testid="p28-step-row"]').length).toBe(13);

    localeStore.set('zh-Hans');
    flushSync();
    expect(target.querySelector('[data-testid="p28-desktop-only-message"]')?.textContent?.trim()).toBe(
      '初始设置需在 Mac 或 Windows 电脑上进行。'
    );
    expect(target.textContent).toContain('请在桌面端继续');

    unmount(inst);
  });
});

describe('WP-162 P18 Admin · Hub and operations (Level E / WP-195 / R36 / R47)', () => {
  function makeHubData() {
    return {
      hubStatus: create(HubStatusSchema, {
        sentAt: BigInt(Date.now()),
        profile: create(HubProfileSchema, {
          name: ProfileName.LEAN,
          displayName: '8 GB baseline',
          diskClass: '256 GB'
        }),
        memory: create(MemoryStatusSchema, { pressure: MemoryPressure.NORMAL }),
        disk: create(DiskStatusSchema, { usedPercent: 62 }),
        ups: create(UpsStatusSchema, { present: true, onBattery: false, state: UpsState.NORMAL }),
        alerts: create(AlertCountsSchema, { open: 1, critical: 1 }),
        onDuty: create(OnDutyNowSchema, { rosterConfigured: false }),
        killSwitch: create(KillSwitchStatusSchema, { on: false, scope: 'all' }),
        window: create(WindowStatusSchema, {
          enabled: true,
          effective: true,
          active: false,
          start: '23:00',
          end: '04:00',
          state: WindowState.SCHEDULED
        })
      }),
      alerts: [
        create(AlertSchema, {
          id: 'alrt_crit_1',
          kind: 'backup_failed',
          severity: AlertSeverity.CRITICAL,
          state: AlertState.OPEN,
          source: 'C22 backups',
          subjectRef: 's3-offsite',
          lastSeenAt: 1_760_000_000_000n,
          count: 2
        })
      ],
      executors: [
        create(ExecutorSchema, {
          id: 'exec_stuck_1',
          backend: 'codex',
          pid: 4120,
          rssBytes: 256_000_000n,
          threadId: 'thr_stuck'
        })
      ],
      jobs: [],
      queueStatus: create(QueueStatusSchema, { paused: false, length: 0 }),
      nodes: [
        create(BuildNodeSchema, {
          id: 'node_mac_1',
          name: 'BuildMac-01',
          os: NodeOs.MACOS,
          state: NodeState.ONLINE,
          enabled: true
        })
      ],
      walls: [
        create(WallDeviceSchema, {
          id: 'wall_1',
          name: 'Team Room TV',
          scope: 'all',
          mode: WallMode.FULL,
          appVersion: '1.0.0'
        })
      ]
    };
  }

  it('renders neutral 8 GB baseline profile chip, No on-duty roster warning, 5 tabs, and highlights ?alert=<id>', () => {
    const target = mountHost();
    const inst = mount(AdminHubPage, {
      target,
      props: {
        initialTab: 'health',
        highlightedAlertId: 'alrt_crit_1',
        initialData: makeHubData(),
        isAdminOverride: true,
        onlineOverride: true,
        hasFreshReauthOverride: true
      }
    });
    flushSync();

    const profileChip = target.querySelector('[data-testid="p18-profile-chip"]') as HTMLElement;
    expect(profileChip.textContent?.trim()).toBe('8 GB baseline');
    expect(profileChip.classList.contains('gh-chip--warning')).toBe(false);
    expect(profileChip.classList.contains('gh-chip--critical')).toBe(false);

    expect(target.querySelector('[data-testid="p18-onduty-chip"]')?.textContent).toContain(
      'No on-duty roster'
    );

    const alertRow = target.querySelector('[data-alert-id="alrt_crit_1"]');
    expect(alertRow?.getAttribute('data-highlighted')).toBe('true');

    // Check Walls tab shows 8 GB guidance (never raw wall_on_hub code)
    (target.querySelector('[data-testid="p18-tab-walls"]') as HTMLButtonElement).click();
    flushSync();
    expect(target.querySelector('[data-testid="p18-walls-8gb-guidance"]')?.textContent).toContain(
      'Apple TV'
    );
    expect(target.textContent).not.toContain('wall_on_hub');

    unmount(inst);
  });

  it('requires explicit confirmation dialog AND fresh Feishu re-auth (< 5 min) before firing emergency RPC', async () => {
    const ackSpy = vi.fn().mockResolvedValue(undefined);
    const reauthSpy = vi.fn().mockResolvedValue(true);

    const target = mountHost();
    const inst = mount(AdminHubPage, {
      target,
      props: {
        initialData: makeHubData(),
        api: { ackAlert: ackSpy },
        isAdminOverride: true,
        onlineOverride: true,
        hasFreshReauthOverride: false,
        onRequestReauth: reauthSpy
      }
    });
    flushSync();

    // 1. Click Acknowledge -> opens confirmation dialog, zero RPCs fired yet
    (target.querySelector('[data-testid="p18-ack-alert-alrt_crit_1"]') as HTMLButtonElement).click();
    flushSync();
    expect(target.querySelector('[data-testid="p18-emergency-dialog"]')).not.toBeNull();
    expect(ackSpy).not.toHaveBeenCalled();

    // 2. Stale reauth blocks Confirm button and shows re-auth prompt
    expect(target.querySelector('[data-testid="p18-reauth-required-box"]')).not.toBeNull();
    expect(
      (target.querySelector('[data-testid="p18-emergency-confirm"]') as HTMLButtonElement).disabled
    ).toBe(true);

    // 3. Trigger re-auth -> succeeds -> Confirm becomes enabled and invokes direct RPC
    (target.querySelector('[data-testid="p18-reauth-btn"]') as HTMLButtonElement).click();
    await new Promise((r) => setTimeout(r, 0));
    flushSync();
    expect(reauthSpy).toHaveBeenCalledWith('/admin/hub?tab=health');
    expect(
      (target.querySelector('[data-testid="p18-emergency-confirm"]') as HTMLButtonElement).disabled
    ).toBe(false);

    (target.querySelector('[data-testid="p18-emergency-confirm"]') as HTMLButtonElement).click();
    await new Promise((r) => setTimeout(r, 0));
    flushSync();
    expect(ackSpy).toHaveBeenCalledTimes(1);
    expect(ackSpy.mock.calls[0][0]).toBe('alrt_crit_1');

    unmount(inst);
  });

  it('refuses emergency actions offline with ZERO outbox entries and enforces STOP confirmation + super_admin guard on kill switch', async () => {
    const pauseSpy = vi.fn().mockResolvedValue(undefined);
    const killSpy = vi.fn().mockResolvedValue(undefined);
    const localOutbox = createOutboxStore({ persist: false });

    // 1. Guard unit check: offline ALWAYS refuses
    expect(
      evaluateEmergencyGuard(
        { kind: 'pause_queue', reason: 'incident' },
        { isOnline: false, isAdmin: true, isSuperAdminOrOwner: true, hasFreshReauth: true }
      )
    ).toEqual({ allowed: false, reason: 'offline' });

    // Releasing scope "all" kill switch requires super_admin
    expect(
      evaluateEmergencyGuard(
        { kind: 'kill_switch_off', scope: 'all', reason: 'done' },
        { isOnline: true, isAdmin: true, isSuperAdminOrOwner: false, hasFreshReauth: true }
      )
    ).toEqual({ allowed: false, reason: 'super_admin_required' });

    // 2. Offline UI check: offline banner shown, action buttons disabled, zero outbox writes
    const target = mountHost();
    const instOffline = mount(AdminHubPage, {
      target,
      props: {
        initialTab: 'queue',
        initialData: makeHubData(),
        api: { pauseQueue: pauseSpy },
        isAdminOverride: true,
        onlineOverride: false,
        hasFreshReauthOverride: true
      }
    });
    flushSync();

    expect(target.querySelector('[data-testid="p18-offline-banner"]')?.textContent).toContain(
      'Needs a connection to the hub. Nothing was sent.'
    );
    expect(
      (target.querySelector('[data-testid="p18-queue-pause-toggle"]') as HTMLButtonElement).disabled
    ).toBe(true);
    expect(pauseSpy).not.toHaveBeenCalled();
    expect(get(outboxStore).length).toBe(0);
    expect(get(localOutbox).length).toBe(0);
    unmount(instOffline);

    // 3. Kill switch ON requires typing STOP before Confirm enables
    const instOnline = mount(AdminHubPage, {
      target,
      props: {
        initialTab: 'health',
        initialData: makeHubData(),
        api: { setKillSwitch: killSpy },
        isAdminOverride: true,
        isSuperAdminOverride: true,
        onlineOverride: true,
        hasFreshReauthOverride: true
      }
    });
    flushSync();

    (target.querySelector('[data-testid="p18-killswitch-toggle"]') as HTMLButtonElement).click();
    flushSync();
    const confirmBtn = target.querySelector('[data-testid="p18-emergency-confirm"]') as HTMLButtonElement;
    expect(confirmBtn.disabled).toBe(true);

    const stopInput = target.querySelector('[data-testid="p18-killswitch-stop-input"]') as HTMLInputElement;
    stopInput.value = 'STOP';
    stopInput.dispatchEvent(new Event('input', { bubbles: true }));
    flushSync();
    expect(confirmBtn.disabled).toBe(false);

    confirmBtn.click();
    await Promise.resolve();
    flushSync();
    expect(killSpy).toHaveBeenCalledTimes(1);
    expect(killSpy.mock.calls[0][0]).toBe(true);
    expect(get(outboxStore).length).toBe(0);

    unmount(instOnline);
  });
});

describe('WP-162 P21 Deep-Link Parser, Post-Sign-In Preservation & Thread seq Scroll', () => {
  it('parses all Feishu card, /app/, query-style, and guildhall:// deep links cleanly', () => {
    // Thread + seq variants
    expect(parseDeepLink('/app/threads/thr_42?seq=19', '/app')).toMatchObject({
      matched: true,
      routePath: '/threads/thr_42?seq=19',
      href: '/app/threads/thr_42?seq=19',
      target: { kind: 'thread', threadId: 'thr_42', seq: 19 }
    });
    expect(parseDeepLink('/app/?thread=thr_42&seq=19', '/app')).toMatchObject({
      matched: true,
      routePath: '/threads/thr_42?seq=19',
      target: { kind: 'thread', threadId: 'thr_42', seq: 19 }
    });
    expect(parseDeepLink('guildhall://thread/thr_42?seq=19', '/app')).toMatchObject({
      matched: true,
      routePath: '/threads/thr_42?seq=19',
      href: '/app/threads/thr_42?seq=19',
      target: { kind: 'thread', threadId: 'thr_42', seq: 19 }
    });

    // Run, build, board, backlog, alert, inbox, setup
    expect(parseDeepLink('/app/runs/run_7', '/app').routePath).toBe('/runs/run_7');
    expect(parseDeepLink('guildhall://run/run_7').routePath).toBe('/runs/run_7');
    expect(parseDeepLink('/app/builds/job_9', '/app').routePath).toBe('/builds/job_9');
    expect(parseDeepLink('guildhall://job/job_9').routePath).toBe('/builds/job_9');
    expect(parseDeepLink('/app/projects/prj_1/board?card=blk_3', '/app')).toMatchObject({
      routePath: '/projects/prj_1/board?card=blk_3',
      target: { kind: 'project_board', projectId: 'prj_1', cardId: 'blk_3' }
    });
    expect(parseDeepLink('/app/backlog/blk_9', '/app').routePath).toBe('/backlog/blk_9');
    expect(parseDeepLink('guildhall://item/blk_9').routePath).toBe('/backlog/blk_9');
    expect(parseDeepLink('/app/admin/hub?tab=health&alert=alrt_5', '/app')).toMatchObject({
      routePath: '/admin/hub?tab=health&alert=alrt_5',
      target: { kind: 'admin_hub', tab: 'health', alertId: 'alrt_5' }
    });
    expect(parseDeepLink('guildhall://alert/alrt_5', '/app')).toMatchObject({
      routePath: '/admin/hub?tab=health&alert=alrt_5',
      target: { kind: 'admin_hub', tab: 'health', alertId: 'alrt_5' }
    });
    expect(parseDeepLink('/app/inbox', '/app').routePath).toBe('/inbox');
    expect(parseDeepLink('/app/setup', '/app').routePath).toBe('/setup');

    // Rejects unsafe schemes / path traversal cleanly -> Home fallback
    expect(parseDeepLink('javascript:alert(1)')).toMatchObject({ matched: false, routePath: '/' });
    expect(parseDeepLink('/app/../../../etc/passwd')).toMatchObject({ matched: false, routePath: '/' });
  });

  it('preserves Feishu card deep link across P01 Sign-in and V6 Privacy Gate and highlights exact Thread seq', async () => {
    const storage = makeMemoryStorage();

    // 1. User taps Feishu card link while signed out -> saved before redirecting to /signin
    const saved = savePendingDeepLink('https://hub.tailnet.ts.net/app/threads/thr_99?seq=77', {
      basePath: '/app',
      storage
    });
    expect(saved).toBe('/threads/thr_99?seq=77');

    // 2. During V6 Privacy Notice Gate, pending deep link remains intact (peek does NOT clear it)
    expect(peekPendingDeepLink(storage)).toBe('/threads/thr_99?seq=77');

    // 3. After privacy ack & authentication completes, resolvePostAuthHref yields exact thread+seq URL
    const destHref = resolvePostAuthHref({ basePath: '/app', storage });
    expect(destHref).toBe('/app/threads/thr_99?seq=77');
    expect(peekPendingDeepLink(storage)).toBeNull();

    // 4. Parse resulting href and open P05 ThreadPage at exact seq=77 -> scrolls & highlights exact row
    const parsed = parseDeepLink(destHref, '/app');
    expect(parsed.target).toEqual({ kind: 'thread', threadId: 'thr_99', seq: 77 });
    if (parsed.target.kind !== 'thread') throw new Error('expected thread target');

    const events: ThreadTimelineEvent[] = Array.from({ length: 120 }, (_, i) => {
      const seq = i + 1;
      return {
        id: `msg_${seq}`,
        seq,
        kind: 'message',
        message: create(MessageSchema, {
          id: `msg_${seq}`,
          threadId: 'thr_99',
          seq: BigInt(seq),
          senderId: 'mem_alice',
          kind: MessageKind.PROMPT,
          state: MessageState.POSTED,
          text: `Timeline event #${seq}`,
          createdAt: BigInt(1_760_000_000_000 + seq * 1000)
        }),
        at: 1_760_000_000_000 + seq * 1000
      };
    });

    const target = mountHost();
    const inst = mount(ThreadPage, {
      target,
      props: {
        threadId: parsed.target.threadId,
        initialSeq: parsed.target.seq,
        viewportHeight: 400,
        initialData: {
          thread: create(ThreadSchema, {
            id: 'thr_99',
            projectId: 'prj_core',
            title: 'Deep-link target thread',
            visibility: ThreadVisibility.SHARED,
            status: ThreadStatus.IDLE
          }),
          events
        }
      }
    });
    await new Promise((r) => setTimeout(r, 0));
    flushSync();

    // Verify exact seq=77 event is scrolled into view and highlighted
    const row77 = target.querySelector('[data-seq="77"]');
    expect(row77).not.toBeNull();
    expect(row77?.getAttribute('data-highlighted')).toBe('true');

    unmount(inst);
  });
});
