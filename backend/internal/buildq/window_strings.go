package buildq

import (
	"fmt"
	"strings"
	"time"
)

// Canonical locale identifiers (R22: Chinese is strictly `zh-Hans` everywhere).
const (
	LocaleEN     = "en"
	LocaleZhHans = "zh-Hans"
)

// Canonical i18n message keys matching i18n/messages/{en,zh-Hans}.yaml (R13, R37, R48, DP §4.9).
// Every window string uses `{start}`, `{end}`, `{countdown}`, `{name}`, or `{time}` placeholders —
// never hardcoded clock literals.
const (
	KeyJobWaitHeavyWindow        = "job.wait.heavyWindow"
	KeyJobWaitNoWindow           = "job.wait.noWindow"
	KeyTurnWaitHeavyWindow       = "turn.wait.heavyWindow"
	KeyTurnWaitHeavyWindowManual = "turn.wait.heavyWindowManual"
	KeyWindowNotNeeded           = "window.notNeeded"
	KeyWindowManualStartedBy     = "window.manual.startedBy"
	KeyWindowBannerBefore        = "window.banner.before"
	KeyWindowBannerDuring        = "window.banner.during"
	KeyWindowBannerManual        = "window.banner.manual"
	KeyHubStatusWindowActive     = "hub.status.windowActive"
	KeyHubStatusWindowManual     = "hub.status.window.manual"
	KeyAdminWindowDrainWaiting   = "admin.window.status.entering"
)

// Templates mirrored verbatim from i18n/messages/en.yaml and i18n/messages/zh-Hans.yaml.
// ZERO hardcoded clock times are permitted in any template.
var windowTemplatesEN = map[string]string{
	KeyJobWaitHeavyWindow:        "Waiting for the heavy-job window ({start}) or a build node",
	KeyJobWaitNoWindow:           `Waiting for a build node, a cloud runner or "Run heavy jobs now"`,
	KeyTurnWaitHeavyWindow:       "Hub is running heavy jobs · coding turns resume at {end} ({countdown}). You can keep chatting.",
	KeyTurnWaitHeavyWindowManual: "Hub is running heavy jobs that {name} started · coding turns resume after them",
	KeyWindowNotNeeded:           "Not needed now",
	KeyWindowManualStartedBy:     "Started by {name} at {time} · ends by {end}",
	KeyWindowBannerBefore:        "Heavy builds start at {start} (in {countdown}). Ask an admin to add a build node to run them sooner.",
	KeyWindowBannerDuring:        "Coding turns resume at {end}. You can keep chatting.",
	KeyWindowBannerManual:        "{name} started heavy jobs at {time}. Coding turns resume when they finish, by {end} at the latest.",
	KeyHubStatusWindowActive:     "Heavy-job window until {end}",
	KeyHubStatusWindowManual:     "Started by {name} at {time} · ends when no heavy job is left, at the latest {end}",
	KeyAdminWindowDrainWaiting:   "{n, plural, one {Waiting for # coding turn to finish} other {Waiting for # coding turns to finish}}",
}

var windowTemplatesZhHans = map[string]string{
	KeyJobWaitHeavyWindow:        "等待重型任务窗口（{start}）或构建节点",
	KeyJobWaitNoWindow:           "等待构建节点、云端构建器或“立即运行重型任务”",
	KeyTurnWaitHeavyWindow:       "中枢正在运行重型任务 · 编码轮次将于 {end} 恢复（{countdown}）。你可以继续聊天。",
	KeyTurnWaitHeavyWindowManual: "中枢正在运行 {name} 启动的重型任务 · 结束后恢复编码轮次",
	KeyWindowNotNeeded:           "当前无需启用",
	KeyWindowManualStartedBy:     "由 {name} 于 {time} 启动 · 最迟 {end} 结束",
	KeyWindowBannerBefore:        "重型构建将于 {start} 开始（还有 {countdown}）。如需更早运行，请联系管理员添加构建节点。",
	KeyWindowBannerDuring:        "编码轮次将于 {end} 恢复。你可以继续聊天。",
	KeyWindowBannerManual:        "{name} 于 {time} 启动了重型任务。任务完成后编码轮次恢复，最迟 {end}。",
	KeyHubStatusWindowActive:     "重型任务窗口进行中，至 {end}",
	KeyHubStatusWindowManual:     "由 {name} 于 {time} 启动 · 重型任务全部完成后结束，最晚 {end}",
	KeyAdminWindowDrainWaiting:   "{n, plural, other {正在等待 # 个编码轮次完成}}",
}

// NormalizeWindowLocale maps locale variants onto the canonical R22 locales (`en` or `zh-Hans`).
func NormalizeWindowLocale(locale string) string {
	low := strings.ToLower(strings.TrimSpace(locale))
	if low == "zh" || strings.HasPrefix(low, "zh-") || strings.HasPrefix(low, "zh_") {
		return LocaleZhHans
	}
	return LocaleEN
}

// RenderWindowTemplate looks up key in the en / zh-Hans catalog and substitutes `{param}`
// placeholders dynamically from params.
func RenderWindowTemplate(key string, params map[string]string, locale string) string {
	loc := NormalizeWindowLocale(locale)
	table := windowTemplatesEN
	if loc == LocaleZhHans {
		table = windowTemplatesZhHans
	}
	tmpl, ok := table[key]
	if !ok {
		return key
	}
	if len(params) == 0 {
		return tmpl
	}
	pairs := make([]string, 0, len(params)*2)
	for k, v := range params {
		pairs = append(pairs, "{"+k+"}", v)
	}
	return strings.NewReplacer(pairs...).Replace(tmpl)
}

// FormatWindowCountdown formats a remaining duration for `{countdown}` placeholders in en or zh-Hans.
func FormatWindowCountdown(d time.Duration, locale string) string {
	if d < 0 {
		d = 0
	}
	totalMin := int((d + time.Minute - 1) / time.Minute) // round up to whole minutes
	if d == 0 {
		totalMin = 0
	}
	hours := totalMin / 60
	mins := totalMin % 60
	if NormalizeWindowLocale(locale) == LocaleZhHans {
		if hours > 0 && mins > 0 {
			return fmt.Sprintf("%d 小时 %d 分钟", hours, mins)
		}
		if hours > 0 {
			return fmt.Sprintf("%d 小时", hours)
		}
		return fmt.Sprintf("%d 分钟", mins)
	}
	if hours > 0 && mins > 0 {
		return fmt.Sprintf("%d h %d min", hours, mins)
	}
	if hours > 0 {
		return fmt.Sprintf("%d h", hours)
	}
	return fmt.Sprintf("%d min", mins)
}

// RenderJobWaitHeavyWindow renders the dynamic wait line for a heavy job waiting for the exclusive
// window using `{start}` and `{end}` strictly from live WindowState (R13, R37).
// When the nightly window is disabled (and not manually active), renders `job.wait.noWindow`.
func RenderJobWaitHeavyWindow(win WindowState, locale string) string {
	if !win.Enabled && !win.Active {
		return RenderWindowTemplate(KeyJobWaitNoWindow, nil, locale)
	}
	return RenderWindowTemplate(KeyJobWaitHeavyWindow, map[string]string{
		"start": win.Start,
		"end":   win.End,
	}, locale)
}

// RenderJobWaitText renders the dynamic window wait string for job j, returning "" when j is not
// waiting on the exclusive window or is marked `node_required` (Master Plan 21.10: `node_required`
// jobs never show `job.wait.heavyWindow`).
func RenderJobWaitText(j *Job, win WindowState, locale string) string {
	if j == nil || j.NodeRequired {
		return ""
	}
	if j.Route != RouteWindow || j.WaitReason != WaitReasonHeavyWindow {
		return ""
	}
	return RenderJobWaitHeavyWindow(win, locale)
}

// RenderTurnWaitHeavyWindow renders `turn.wait.heavyWindow` with dynamic `{end}` and `{countdown}`
// derived strictly from live WindowState and current wall time (R13, R37, R48).
func RenderTurnWaitHeavyWindow(win WindowState, now time.Time, locale string) string {
	var rem time.Duration
	if win.NextEndAt != nil {
		rem = time.UnixMilli(*win.NextEndAt).Sub(now)
	}
	return RenderWindowTemplate(KeyTurnWaitHeavyWindow, map[string]string{
		"start":     win.Start,
		"end":       win.End,
		"countdown": FormatWindowCountdown(rem, locale),
	}, locale)
}

// RenderTurnWaitHeavyWindowManual renders `turn.wait.heavyWindowManual` with dynamic `{name}` and
// `{end}` when an on-demand manual window (`RunHeavyJobsNow`) is active.
func RenderTurnWaitHeavyWindowManual(win WindowState, locale string) string {
	name := ""
	if win.Manual != nil {
		name = win.Manual.ByName
		if name == "" {
			name = win.Manual.By
		}
	}
	return RenderWindowTemplate(KeyTurnWaitHeavyWindowManual, map[string]string{
		"name": name,
		"end":  win.End,
	}, locale)
}

// RenderManualStartedBy renders `window.manual.startedBy` ("Started by {name} at {time} · ends by {end}")
// for P18, job cards, turn cards, and the P02 strip (R14, R48).
func RenderManualStartedBy(win WindowState, loc *time.Location, locale string) string {
	if win.Manual == nil {
		return ""
	}
	if loc == nil {
		loc = time.Local
	}
	name := win.Manual.ByName
	if name == "" {
		name = win.Manual.By
	}
	atStr := time.UnixMilli(win.Manual.At).In(loc).Format("15:04")
	return RenderWindowTemplate(KeyWindowManualStartedBy, map[string]string{
		"name": name,
		"time": atStr,
		"end":  win.End,
	}, locale)
}

// RenderWindowBannerBefore renders `window.banner.before` using `{start}` and `{countdown}`
// strictly from live WindowState.
func RenderWindowBannerBefore(win WindowState, now time.Time, locale string) string {
	var rem time.Duration
	if win.NextStartAt != nil {
		rem = time.UnixMilli(*win.NextStartAt).Sub(now)
	}
	return RenderWindowTemplate(KeyWindowBannerBefore, map[string]string{
		"start":     win.Start,
		"end":       win.End,
		"countdown": FormatWindowCountdown(rem, locale),
	}, locale)
}

// RenderWindowBannerDuring renders `window.banner.during` (or `window.banner.manual` when manual)
// using `{end}`, `{name}`, and `{time}` strictly from live WindowState.
func RenderWindowBannerDuring(win WindowState, loc *time.Location, locale string) string {
	if win.Manual != nil {
		if loc == nil {
			loc = time.Local
		}
		name := win.Manual.ByName
		if name == "" {
			name = win.Manual.By
		}
		atStr := time.UnixMilli(win.Manual.At).In(loc).Format("15:04")
		return RenderWindowTemplate(KeyWindowBannerManual, map[string]string{
			"name": name,
			"time": atStr,
			"end":  win.End,
		}, locale)
	}
	return RenderWindowTemplate(KeyWindowBannerDuring, map[string]string{
		"start": win.Start,
		"end":   win.End,
	}, locale)
}

// RenderWindowNotNeeded returns the localized "Not needed now" status label (`window.notNeeded`).
func RenderWindowNotNeeded(locale string) string {
	return RenderWindowTemplate(KeyWindowNotNeeded, nil, locale)
}

// RenderHubStatusWindowActive renders `hub.status.windowActive` ("Heavy-job window until {end}")
// using `{end}` strictly from live WindowState.
func RenderHubStatusWindowActive(win WindowState, locale string) string {
	return RenderWindowTemplate(KeyHubStatusWindowActive, map[string]string{
		"start": win.Start,
		"end":   win.End,
	}, locale)
}

// RenderWindowDrainWaiting renders `admin.window.status.entering` with pluralized count n.
func RenderWindowDrainWaiting(n int, locale string) string {
	if NormalizeWindowLocale(locale) == LocaleZhHans {
		return fmt.Sprintf("正在等待 %d 个编码轮次完成", n)
	}
	if n == 1 {
		return "Waiting for 1 coding turn to finish"
	}
	return fmt.Sprintf("Waiting for %d coding turns to finish", n)
}
