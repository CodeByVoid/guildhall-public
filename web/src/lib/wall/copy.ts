// Bilingual (`en` & `zh-Hans` ONLY — R22) copy for WP-311 Web Wall (`/wall/`) and
// P18 › Walls Chrome kiosk launch instructions.
// Rules enforced:
//   - Chinese locale is strictly `zh-Hans` (never `zh-CN`).
//   - ZERO hardcoded exclusive-window times (never `01:00` or `05:00`).
//   - ZERO raw `wall_on_hub` error code in any user-facing string.

import { normalizeLocale, translate, type Locale } from '$lib/l10n';

export const wallCopy = {
  en: {
    wallTitle: 'Guild Hall TV Wall',
    readOnlyBadge: 'Read-only display',
    projectsRunning: 'Projects running',
    agentsWorking: 'Agents working',
    threadsLive: 'Threads live',
    peopleOnline: 'People online',
    projectsPanelTitle: 'Projects',
    liveThreadsTitle: 'Live shared threads',
    summaryPanelTitle: 'Room summary',
    summaryActiveThreads: 'Active shared threads',
    summaryWaitingThreads: 'Waiting on a person',
    summaryRunningJobs: 'Build queue depth',
    summaryNoTextNotice: 'Summary mode · counts and stages only',
    noActiveThreads: 'No active shared threads in scope.',
    noProjects: 'No projects in scope.',
    buildQueueTitle: 'Build queue',
    buildQueueIdle: 'Build queue idle',
    buildLogTailTitle: 'Running build log',
    nextUpLabel: 'Next',
    moreWaitingSuffix: 'waiting',
    reconnectingOverlay: 'Reconnecting…',
    reconnectingSubtext: 'Showing last received wall state',
    ambientTitle: 'Evening ambient summary',
    ambientDaySummaryTitle: 'Today at a glance',
    ambientTomorrowTitle: "Tomorrow's schedule",
    ambientActiveProjects: 'Active projects',
    ambientSharedThreads: 'Shared threads',
    ambientRunningTurns: 'Agent runs',
    ambientQueuedBuilds: 'Queued builds',
    ambientNoSchedule: 'No scheduled jobs listed for tomorrow.',
    pairingTitle: 'Pair this TV wall',
    pairingCodeHeading: 'Pairing code',
    pairingExpiresIn: 'Code refreshes in',
    pairingRefreshCode: 'New code',
    pairingHubAddress: 'Hub address',
    pairingCheckingHub: 'Checking wall status…',
    pairingRevokedBanner: 'This wall was revoked in Admin › Walls. Pair again with the new code.',
    pairingCodeInvalid: 'This code is not valid. Codes last 10 minutes; check the wall for a new one.',
    pairingStep1: 'Open Guild Hall on Mac or Windows.',
    pairingStep2: 'Go to Admin › Hub and operations › Walls › Pair a wall.',
    pairingStep3: 'Enter the 6-character code above. New walls start in Full mode for shared threads (private threads never appear).',
    onHubOptionAppleTV: 'Option 1 · Install Guild Hall TV on an Apple TV 4K',
    onHubOptionBrowser: 'Option 2 · Open this wall address in a browser on another computer or TV',
    onHubRetryCheck: 'Check again',
    stageRequirements: 'Req',
    stageDesign: 'Design',
    stageDevelopment: 'Dev',
    stageTesting: 'Test',
    stageRelease: 'Release',
    stageRetrospective: 'Retro',
    statusRunning: 'Running',
    statusWaiting: 'Waiting',
    statusNeedsInput: 'Needs input',
    statusRedLine: 'Red line',
    statusIdle: 'Idle',
    statusDone: 'Done',
    kioskSectionTitle: 'Browser kiosk setup (Web wall /wall/)',
    kioskSummary: 'Run the read-only web wall on a TV browser or mini PC (Chrome --kiosk).',
    kioskWallUrlLabel: 'Web wall URL',
    kioskCommandLabel: 'Chrome kiosk launch command',
    kioskReloadNote: 'The web wall reloads cleanly at 04:00 hub local time to keep long-running browser memory flat (<= 300 MB).',
    kioskTvBrowserNote: 'On a smart TV browser, open the URL above in full screen and enter the 6-character code in desktop Admin › Walls.',
    kiosk8GBNote: 'On an 8 GB baseline hub, run the browser kiosk on another computer or use Apple TV rather than opening /wall/ on the hub itself.',
    copyCommand: 'Copy command',
    copied: 'Copied'
  },
  'zh-Hans': {
    wallTitle: '百工坊电视墙',
    readOnlyBadge: '只读展示',
    projectsRunning: '运行中项目',
    agentsWorking: '工作中智能体',
    threadsLive: '活跃线程',
    peopleOnline: '在线成员',
    projectsPanelTitle: '项目进度',
    liveThreadsTitle: '实时共享线程',
    summaryPanelTitle: '房间摘要',
    summaryActiveThreads: '活跃共享线程',
    summaryWaitingThreads: '等待成员处理',
    summaryRunningJobs: '构建队列深度',
    summaryNoTextNotice: '摘要模式 · 仅显示计数与阶段',
    noActiveThreads: '当前范围内暂无活跃共享线程。',
    noProjects: '当前范围内暂无项目。',
    buildQueueTitle: '构建队列',
    buildQueueIdle: '构建队列空闲',
    buildLogTailTitle: '运行中构建日志',
    nextUpLabel: '接下来',
    moreWaitingSuffix: '个等待中',
    reconnectingOverlay: '正在重新连接…',
    reconnectingSubtext: '正在展示上次收到的电视墙状态',
    ambientTitle: '夜间氛围摘要',
    ambientDaySummaryTitle: '今日概览',
    ambientTomorrowTitle: '明日日程',
    ambientActiveProjects: '活跃项目',
    ambientSharedThreads: '共享线程',
    ambientRunningTurns: '智能体运行',
    ambientQueuedBuilds: '排队构建',
    ambientNoSchedule: '明日暂无已排期任务。',
    pairingTitle: '配对此电视墙',
    pairingCodeHeading: '配对码',
    pairingExpiresIn: '配对码刷新倒计时',
    pairingRefreshCode: '刷新配对码',
    pairingHubAddress: '中枢地址',
    pairingCheckingHub: '正在检查电视墙状态…',
    pairingRevokedBanner: '此电视墙已在“管理 › 电视墙”中被撤销，请使用新配对码重新配对。',
    pairingCodeInvalid: '此配对码无效。配对码有效期为 10 分钟，请在电视墙上查看新的配对码。',
    pairingStep1: '在 Mac 或 Windows 上打开百工坊桌面端。',
    pairingStep2: '前往 管理 › 中枢与运维 › 电视墙 › 配对电视墙。',
    pairingStep3: '输入上方 6 位配对码。新配对电视墙默认以完整模式显示共享线程（私有线程永不显示）。',
    onHubOptionAppleTV: '方式一 · 在 Apple TV 4K 上安装“百工坊 TV”应用',
    onHubOptionBrowser: '方式二 · 在另一台电脑或电视浏览器中打开此电视墙地址',
    onHubRetryCheck: '重新检查',
    stageRequirements: '需求',
    stageDesign: '设计',
    stageDevelopment: '开发',
    stageTesting: '测试',
    stageRelease: '发布',
    stageRetrospective: '复盘',
    statusRunning: '运行中',
    statusWaiting: '等待中',
    statusNeedsInput: '需人工回复',
    statusRedLine: '红线审批',
    statusIdle: '空闲',
    statusDone: '已完成',
    kioskSectionTitle: '浏览器大屏模式设置（Web 电视墙 /wall/）',
    kioskSummary: '在电视浏览器或迷你主机上运行只读 Web 电视墙（Chrome --kiosk）。',
    kioskWallUrlLabel: 'Web 电视墙地址',
    kioskCommandLabel: 'Chrome 全屏大屏启动命令',
    kioskReloadNote: 'Web 电视墙会在中枢当地时间 04:00 自动执行清洁重载，保持长期运行内存平稳（<= 300 MB）。',
    kioskTvBrowserNote: '在智能电视浏览器中全屏打开上方地址，然后在桌面端“管理 › 电视墙”输入 6 位配对码即可。',
    kiosk8GBNote: '在 8 GB 基准中枢上，请在另一台电脑的浏览器或 Apple TV 上运行电视墙，不要在中枢本机打开 /wall/。',
    copyCommand: '复制命令',
    copied: '已复制'
  }
} as const;

export type WallCopyKey = keyof (typeof wallCopy)['en'];

export function wallCopyOf(localeInput: Locale | string, key: WallCopyKey): string {
  const loc = normalizeLocale(localeInput);
  return wallCopy[loc][key];
}

/**
 * Format friendly 8 GB hub guidance (`wall.pair.onHub` / `wall.onHub.guidance`) in `en` or `zh-Hans`.
 * NEVER includes the raw `wall_on_hub` wire error code.
 */
export function formatWallOnHubGuidance(
  localeInput: Locale | string,
  wallUrl: string,
  variant: 'wall.pair.onHub' | 'wall.onHub.guidance' | 'wall.onHub.body' = 'wall.onHub.guidance'
): { readonly title: string; readonly body: string; readonly key: string } {
  const loc = normalizeLocale(localeInput);
  const safeUrl = wallUrl.trim() || 'https://guildhall.local/wall/';
  const title = translate(loc, 'wall.onHub.title');
  if (variant === 'wall.pair.onHub') {
    const body =
      loc === 'zh-Hans'
        ? `电视墙运行在 Apple TV 或另一台电脑的浏览器上，而不是在本中枢上，以便中枢把内存留给智能体。请在 Apple TV 上安装百工坊 TV，或在另一台电脑的浏览器中打开 ${safeUrl}，然后输入其显示的配对码。`
        : `The wall runs on an Apple TV or in a browser on another computer, not on this hub, so the hub keeps its memory for agents. Install Guild Hall TV on the Apple TV, or open ${safeUrl} in a browser on another computer, then enter the code it shows.`;
    return { title, body, key: 'wall.pair.onHub' };
  }
  if (variant === 'wall.onHub.body') {
    return {
      title,
      body: translate(loc, 'wall.onHub.body', { wall_url: safeUrl }),
      key: 'wall.onHub.body'
    };
  }
  return {
    title,
    body: translate(loc, 'wall.onHub.guidance', { wall_url: safeUrl }),
    key: 'wall.onHub.guidance'
  };
}

/** Build the Chrome kiosk CLI command for a given hub `/wall/` URL. */
export function buildChromeKioskCommand(wallUrl: string): string {
  const safeUrl = wallUrl.trim() || 'https://guildhall.local/wall/';
  return `google-chrome --kiosk --app="${safeUrl}" --noerrdialogs --disable-infobars --disable-session-crashed-bubble`;
}
