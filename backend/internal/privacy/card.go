package privacy

import (
	"fmt"
	"strconv"
	"strings"
)

// RenderNoticeText substitutes the `{days}` placeholder in a privacy notice template with the live
// `privacy.prompt_retention_days` value (default 180 when promptRetentionDays <= 0).
func RenderNoticeText(tmpl string, promptRetentionDays int) string {
	if promptRetentionDays <= 0 {
		promptRetentionDays = DefaultPromptRetentionDays
	}
	return strings.ReplaceAll(tmpl, "{days}", strconv.Itoa(promptRetentionDays))
}

// GenerateWhatIsRecordedCard produces the structured "What is recorded / never recorded" card
// payload shown permanently in P17 Settings › Privacy and diagnostics and P24 Usage ledger
// (Master Plan Part 16.3, Dev Plan §14.1, R22, R38, WP-185 step 6).
//
// All dynamic items (active-time tracking state, prompt retention days, crash reports state)
// reflect live values from internal/settings; `ShowQ17PendingBanner` is always false in v6.
func GenerateWhatIsRecordedCard(
	noticeVersion, ackedVersion int32,
	ackedAt *int64,
	snap SettingsSnapshot,
	contact ContactAdmin,
) WhatIsRecordedCard {
	days := snap.PromptRetentionDays
	if days <= 0 {
		days = DefaultPromptRetentionDays
	}
	diagDays := snap.DiagnosticsRetentionDays
	if diagDays <= 0 {
		diagDays = DefaultDiagnosticsRetentionDays
	}
	if strings.TrimSpace(contact.Name) == "" {
		contact = ContactAdmin{
			MemberID: contact.MemberID,
			Name:     DefaultContactAdminName,
			Source:   ContactSourceDefault,
		}
	}

	var activeItem CardItem
	if snap.ActiveTimeEnabled {
		activeItem = CardItem{
			ID:     "active_time",
			Key:    "privacy.card.activeTime",
			TextEN: "Active time in Guild Hall, in 5-minute blocks",
			TextZH: "百工坊中的活跃时间，按 5 分钟为单位",
			Active: true,
		}
	} else {
		activeItem = CardItem{
			ID:     "active_time",
			Key:    "privacy.card.activeTimeOff",
			TextEN: "Active time: not recorded (turned off by an admin)",
			TextZH: "活跃时间：不记录（已被管理员关闭）",
			Active: false,
		}
	}

	daysStr := strconv.Itoa(days)
	promptsItem := CardItem{
		ID:     "prompts",
		Key:    "privacy.card.prompts",
		TextEN: fmt.Sprintf("Prompts and messages you send · prompt text kept %d days", days),
		TextZH: fmt.Sprintf("你发送的提示和消息 · 提示文本保留 %d 天", days),
		Params: map[string]string{"days": daysStr},
		Active: true,
	}

	usageItem := CardItem{
		ID:     "usage",
		Key:    "privacy.card.usage",
		TextEN: "Tasks, turns, builds, tokens and cost",
		TextZH: "任务、轮次、构建、令牌用量和费用",
		Active: true,
	}

	var crashItem CardItem
	if !snap.CrashReportsEnabled {
		crashItem = CardItem{
			ID:     "crash_reports",
			Key:    "settings.privacy.crashDisabled",
			TextEN: "Crash reports are turned off for everyone by an admin",
			TextZH: "管理员已为所有人关闭崩溃报告",
			Active: false,
		}
	} else {
		crashItem = CardItem{
			ID:     "crash_reports",
			Key:    "privacy.card.crash",
			TextEN: "Crash reports (you can turn them off)",
			TextZH: "崩溃报告（你可以关闭）",
			Params: map[string]string{"retention_days": strconv.Itoa(diagDays)},
			Active: snap.EffectiveCrashReports,
		}
	}

	neverItems := []CardItem{
		{
			ID:     "keystrokes",
			Key:    "privacy.never.keystrokes",
			TextEN: "Keystrokes",
			TextZH: "按键",
			Active: false,
		},
		{
			ID:     "screen_content",
			Key:    "privacy.never.screen",
			TextEN: "Screen content",
			TextZH: "屏幕内容",
			Active: false,
		},
		{
			ID:     "outside_activity",
			Key:    "privacy.never.outsideApp",
			TextEN: "Activity outside the Guild Hall app",
			TextZH: "Guild Hall 应用以外的活动",
			Active: false,
		},
		{
			ID:     "location",
			Key:    "privacy.never.location",
			TextEN: "Location",
			TextZH: "位置",
			Active: false,
		},
		{
			ID:     "camera_microphone",
			Key:    "privacy.never.cameraMicrophone",
			TextEN: "Camera or microphone",
			TextZH: "摄像头或麦克风",
			Active: false,
		},
		{
			ID:     "private_threads",
			Key:    "privacy.never.privateThreads",
			TextEN: "Text of private threads for ledgers and dashboards",
			TextZH: "台账和仪表盘中的私有会话文字",
			Active: false,
		},
	}

	return WhatIsRecordedCard{
		NoticeVersion:             noticeVersion,
		AckedVersion:              ackedVersion,
		AckedAt:                   ackedAt,
		ActiveTimeEnabled:         snap.ActiveTimeEnabled,
		PromptRetentionDays:       days,
		CrashReportsAdminEnabled:  snap.CrashReportsEnabled,
		CrashReportsMemberEnabled: snap.MemberCrashReports,
		CrashReportsEffective:     snap.EffectiveCrashReports,
		DiagnosticsRetentionDays:  diagDays,
		ContactAdmin:              contact,
		TitleKey:                  "privacy.card.title",
		TitleEN:                   "What is recorded / never recorded",
		TitleZH:                   "记录哪些内容 / 从不记录哪些内容",
		Recorded:                  []CardItem{activeItem, promptsItem, usageItem, crashItem},
		NeverRecorded:             neverItems,
		NeverSummaryKey:           "privacy.card.never",
		NeverSummaryEN:            "Never: keystrokes, screen, activity outside Guild Hall, location, camera, microphone, private-thread text in team views",
		NeverSummaryZH:            "从不记录：按键、屏幕、百工坊之外的活动、位置、摄像头、麦克风、私有线程在团队视图中的文本",
		ReadNoticeKey:             "privacy.card.readNotice",
		ReadNoticeEN:              fmt.Sprintf("Read the full notice (version %d)", noticeVersion),
		ReadNoticeZH:              fmt.Sprintf("阅读完整说明（第 %d 版）", noticeVersion),
		ShowQ17PendingBanner:      false,
	}
}
