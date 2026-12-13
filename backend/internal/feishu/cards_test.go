package feishu_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

// TestWP110_Acceptance1_AllBilingualCardsValidAndNoHardcodedWindowTimes verifies WP-110 Acceptance 1:
//   - Every card template renders valid Feishu interactive card JSON in both en and zh-Hans (R22).
//   - Zero hardcoded exclusive-window times ("01:00" / "05:00") anywhere in the catalog or rendered cards.
//   - All rendered cards are accepted cleanly by FakeFeishu.
//   - Enforces §0.2 item 13, R6 ("Sign off release" / "签核发布", never "Approve" in Guild Hall),
//     routing labels (hub/node:/cloud:), "Signed with" / "Unsigned" Windows labels, and V6 alert.card.
func TestWP110_Acceptance1_AllBilingualCardsValidAndNoHardcodedWindowTimes(t *testing.T) {
	t.Parallel()

	// 1. Verify catalog parity and zero hardcoded "01:00" / "05:00" across all template strings.
	enCat, zhCat := feishu.AllTemplateCatalogValues()
	for k, v := range enCat {
		if _, ok := zhCat[k]; !ok {
			t.Errorf("i18n key %q present in en catalog but missing in zh-Hans", k)
		}
		assertNoHardcodedWindowTime(t, "en:"+k, v)
	}
	for k, v := range zhCat {
		if _, ok := enCat[k]; !ok {
			t.Errorf("i18n key %q present in zh-Hans catalog but missing in en", k)
		}
		assertNoHardcodedWindowTime(t, "zh-Hans:"+k, v)
	}

	// Verify R22 locale normalization (zh-CN -> zh-Hans).
	if got := feishu.NormalizeLocale("zh-CN"); got != feishu.LocaleZhHans {
		t.Fatalf("NormalizeLocale(zh-CN) = %q, want %q", got, feishu.LocaleZhHans)
	}
	if got := feishu.NormalizeLocale("en-US"); got != feishu.LocaleEN {
		t.Fatalf("NormalizeLocale(en-US) = %q, want %q", got, feishu.LocaleEN)
	}

	now := time.Date(2026, 12, 13, 14, 30, 0, 0, time.UTC)
	clock := testkit.NewClock(now)
	srv := newFeishuTestServer(t, clock)
	client, err := feishu.NewClient(feishu.ClientConfig{
		APIBase:   srv.URL(),
		AppID:     srv.base.AppID(),
		AppSecret: secrets.NewSecret(srv.base.AppSecret()),
		Now:       clock.Now,
		Sleep: func(_ context.Context, d time.Duration) error {
			clock.Advance(d)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	links := feishu.DeepLinkConfig{
		NativeScheme:    "guildhall",
		H5BaseURL:       "https://app.guildhall.example",
		AppsDownloadURL: "https://downloads.guildhall.example",
	}

	// Build every card family in both locales using custom non-default window times (22:30–02:30).
	type cardCase struct {
		name      string
		render    func(loc feishu.Locale) feishu.Card
		mustEN    []string
		mustZH    []string
		forbidAll []string
	}

	longSummary := strings.Repeat("a", 200)
	cases := []cardCase{
		{
			name: "thread_status_window_wait",
			render: func(loc feishu.Locale) feishu.Card {
				c, err := feishu.RenderThreadStatusCard(loc, links, feishu.ThreadStatusCardData{
					ThreadID:        "thr_01",
					Title:           "Refactor checkout",
					Status:          "waiting_window",
					ActiveActor:     "Lin",
					WaitReason:      "heavy_window",
					WindowStart:     "22:30",
					WindowEnd:       "02:30",
					WindowCountdown: "1h 15m",
					QueuePosition:   2,
					QueueETA:        "22:35",
					Route:           "node:lin-mac",
					LastStep:        "Unit tests passed",
					LatestSummary:   longSummary,
				})
				if err != nil {
					t.Fatalf("RenderThreadStatusCard: %v", err)
				}
				return c
			},
			mustEN:    []string{"22:30", "02:30", "1h 15m", "node:lin-mac", "Open in Guild Hall"},
			mustZH:    []string{"22:30", "02:30", "1h 15m", "node:lin-mac", "在 Guild Hall 中打开"},
			forbidAll: []string{strings.Repeat("a", 125)}, // C34 <= 120 rune summary cap
		},
		{
			name: "run_card",
			render: func(loc feishu.Locale) feishu.Card {
				return feishu.RenderRunCard(loc, links, feishu.RunCardData{
					RunID:    "run_01",
					Kind:     "work_order",
					State:    "running",
					Backend:  "hermes",
					Model:    "claude-sonnet",
					Actor:    "Ada",
					Duration: 95 * time.Second,
					Step:     "Applying patch",
					Summary:  "Updating checkout tests",
				})
			},
			mustEN: []string{"run_01", "hermes", "1m 35s"},
			mustZH: []string{"run_01", "hermes", "1m 35s"},
		},
		{
			name: "approval_waiting_red_line",
			render: func(loc feishu.Locale) feishu.Card {
				return feishu.RenderApprovalWaitingCard(loc, links, feishu.ApprovalWaitingCardData{
					ApprovalID:        "apr_01",
					ThreadID:          "thr_01",
					Category:          "production_deploy",
					ApproverRole:      "executive",
					RequesterName:     "Ada",
					Summary:           "Promote release to prod",
					State:             "pending",
					Deadline:          now.Add(24 * time.Hour),
					FeishuApprovalURL: "https://applink.feishu.cn/approval/fapr_1",
				})
			},
			mustEN: []string{"Open in Feishu", "Executives (Chairman / CTO in Feishu)", "Open in Guild Hall"},
			mustZH: []string{"在飞书中打开", "高管", "在 Guild Hall 中打开"},
		},
		{
			name: "release_signoff_card",
			render: func(loc feishu.Locale) feishu.Card {
				return feishu.RenderReleaseSignOffCard(loc, links, feishu.ReleaseSignOffCardData{
					RequestID:       "apr_rel_1",
					ThreadID:        "thr_rel_1",
					AppKey:          "guild-ios",
					Version:         "2.1.0",
					BuildNumber:     412,
					Kind:            "release",
					State:           "held",
					RequiredSigners: 1,
					Deadline:        now.Add(24 * time.Hour),
				})
			},
			mustEN:    []string{"Sign off release", "guild-ios", "412"},
			mustZH:    []string{"签核发布", "guild-ios", "412"},
			forbidAll: []string{`"Approve"`, `"批准"`},
		},
		{
			name: "build_result_signed_cloud",
			render: func(loc feishu.Locale) feishu.Card {
				return feishu.RenderBuildResultCard(loc, links, feishu.BuildResultCardData{
					JobID:          "job_01",
					ProjectName:    "ShopApp",
					Kind:           "release",
					Result:         "passed",
					Duration:       4 * time.Minute,
					TestsPassed:    128,
					TestsFailed:    0,
					Route:          "cloud:gh-arm64",
					SigningSummary: "guild-hall · App Store · devinfo abc1234",
				})
			},
			mustEN: []string{"cloud:gh-arm64", "Signed with: guild-hall · App Store · devinfo abc1234", "128 passed"},
			mustZH: []string{"cloud:gh-arm64", "签名方式：guild-hall · App Store · devinfo abc1234", "通过 128"},
		},
		{
			name: "build_result_windows_unsigned_node",
			render: func(loc feishu.Locale) feishu.Card {
				return feishu.RenderBuildResultCard(loc, links, feishu.BuildResultCardData{
					JobID:           "job_win_01",
					ProjectName:     "DesktopClient",
					Kind:            "package",
					Result:          "passed",
					Duration:        2 * time.Minute,
					Route:           "node:win-builder-1",
					WindowsProvider: "none",
				})
			},
			mustEN: []string{"node:win-builder-1", "Unsigned"},
			mustZH: []string{"node:win-builder-1", "未签名"},
		},
		{
			name: "build_result_hub_route",
			render: func(loc feishu.Locale) feishu.Card {
				return feishu.RenderBuildResultCard(loc, links, feishu.BuildResultCardData{
					JobID:       "job_hub_01",
					ProjectName: "Core",
					Kind:        "test",
					Result:      "failed",
					Duration:    45 * time.Second,
					Route:       "hub",
					TestsPassed: 10,
					TestsFailed: 2,
				})
			},
			mustEN: []string{"hub", "Failed"},
			mustZH: []string{"中枢", "失败"},
		},
		{
			name: "brief_card",
			render: func(loc feishu.Locale) feishu.Card {
				return feishu.RenderBriefCard(loc, links, feishu.BriefCardData{
					Date:           "2026-12-13",
					ActiveProjects: 3,
					LiveThreads:    7,
					Highlights:     []string{"Checkout PR merged"},
					WaitingItems:   []string{"1 release awaiting sign-off"},
				})
			},
			mustEN: []string{"Morning brief", "3 projects · 7 live threads"},
			mustZH: []string{"晨间简报", "3 个项目 · 7 个活跃线程"},
		},
		{
			name: "report_card",
			render: func(loc feishu.Locale) feishu.Card {
				return feishu.RenderReportCard(loc, links, feishu.ReportCardData{
					ReportID:     "rep_01",
					Kind:         "weekly",
					Scope:        "Team",
					Period:       "2026-W50",
					Summary:      "All releases green.",
					MetricsLines: []string{"Build queue p50: 12s", "Alerts acked median: 3m"},
					FeishuDocURL: "https://example.feishu.cn/docx/doc_1",
				})
			},
			mustEN: []string{"Weekly report", "Open Feishu Doc"},
			mustZH: []string{"周报", "打开飞书文档"},
		},
		{
			name: "interrupted_card",
			render: func(loc feishu.Locale) feishu.Card {
				return feishu.RenderInterruptedCard(loc, links, feishu.InterruptedCardData{
					ThreadID:           "thr_02",
					Title:              "Deploy payment hook",
					RestartedAt:        now,
					ConfirmedSideKinds: []string{"feishu.message.post"},
					UncertainSideKinds: []string{"git.push"},
				})
			},
			mustEN:    []string{"Interrupted", "14:30", "git.push", "Open in Guild Hall"},
			mustZH:    []string{"已中断", "14:30", "git.push", "在 Guild Hall 中打开"},
			forbidAll: []string{`"Continue"`, `"继续执行"`}, // C34: no Continue button on card
		},
		{
			name: "expiry_notice_card",
			render: func(loc feishu.Locale) feishu.Card {
				return feishu.RenderExpiryNoticeCard(loc, links, feishu.ExpiryNoticeCardData{
					ItemKind:      "Apple Distribution Certificate",
					AppKey:        "guild-ios",
					ExpiresAt:     now.Add(7 * 24 * time.Hour),
					DaysRemaining: 7,
				})
			},
			mustEN: []string{"7 days left", "guild-ios"},
			mustZH: []string{"剩余 7 天", "guild-ios"},
		},
		{
			name: "invite_card",
			render: func(loc feishu.Locale) feishu.Card {
				return feishu.RenderInviteCard(loc, links, feishu.InviteCardData{
					AdminName: "Taylor",
					Roles:     []string{"member", "developer"},
					Projects:  []string{"ShopApp"},
				})
			},
			mustEN: []string{"Taylor invited you to Guild Hall", "Open Guild Hall", "Get the apps", "Read what Guild Hall records"},
			mustZH: []string{"Taylor 邀请你加入百工坊", "打开百工坊", "下载应用", "查看百工坊记录哪些内容"},
		},
		{
			name: "invite_resent_card",
			render: func(loc feishu.Locale) feishu.Card {
				return feishu.RenderInviteCard(loc, links, feishu.InviteCardData{Resent: true})
			},
			mustEN: []string{"Invite resent"},
			mustZH: []string{"邀请已重新发送"},
		},
		{
			name: "ownership_transfer_card",
			render: func(loc feishu.Locale) feishu.Card {
				return feishu.RenderOwnershipTransferCard(loc, links, feishu.OwnershipTransferCardData{
					TransferID: "otr_01",
					FromName:   "Taylor",
					ExpiresAt:  now.Add(24 * time.Hour),
				})
			},
			mustEN: []string{"Ownership transfer waiting for you", "24 hours"},
			mustZH: []string{"所有权转移等待你确认", "24 小时"},
		},
		{
			name: "twoperson_card",
			render: func(loc feishu.Locale) feishu.Card {
				return feishu.RenderTwoPersonCard(loc, links, feishu.TwoPersonCardData{
					RequestID:     "tpr_01",
					Action:        "grant_super_admin",
					Target:        "mem_bob",
					InitiatorName: "Taylor",
					RequiredRole:  "super_admin",
					ExpiresAt:     now.Add(24 * time.Hour),
				})
			},
			mustEN: []string{"Two-person confirmation needed", "grant_super_admin"},
			mustZH: []string{"需要第二人确认", "grant_super_admin"},
		},
		{
			name: "solo_delay_card",
			render: func(loc feishu.Locale) feishu.Card {
				return feishu.RenderSoloDelayCard(loc, links, feishu.SoloDelayCardData{
					RequestID:     "tpr_02",
					Action:        "rotate_hub_age_identity",
					Target:        "hub",
					InitiatorName: "Taylor",
					State:         "pending_delay",
					ExecutesAt:    now.Add(10 * time.Minute),
				})
			},
			mustEN: []string{"Solo mode: no second person", "rotate_hub_age_identity"},
			mustZH: []string{"单人模式：无第二确认人", "rotate_hub_age_identity"},
		},
		{
			name: "onduty_card_start",
			render: func(loc feishu.Locale) feishu.Card {
				return feishu.RenderOnDutyCard(loc, links, feishu.OnDutyCardData{
					NoticeType: "start",
					SlotKind:   "primary",
					Start:      now,
					End:        now.Add(7 * 24 * time.Hour),
					OpenAlerts: 2,
				})
			},
			mustEN: []string{"You are on duty (primary)", "Open alert inbox"},
			mustZH: []string{"值班（主值班）", "打开告警收件箱"},
		},
		{
			name: "handover_card",
			render: func(loc feishu.Locale) feishu.Card {
				return feishu.RenderHandoverCard(loc, links, feishu.HandoverCardData{
					HandoverID: "hnd_01",
					FromName:   "Lin",
					ItemCount:  2,
					Items:      []string{"Weekly brief automation", "iOS build node"},
				})
			},
			mustEN: []string{"Lin handed you 2 items"},
			mustZH: []string{"Lin 向你移交了 2 项"},
		},
		{
			name: "privacy_notice_card",
			render: func(loc feishu.Locale) feishu.Card {
				return feishu.RenderPrivacyNoticeCard(loc, links, feishu.PrivacyNoticeCardData{
					Version: 2,
					Summary: "Updated retention window to 180 days.",
				})
			},
			mustEN:    []string{"version 2", "Read now"},
			mustZH:    []string{"第 2 版", "立即阅读"},
			forbidAll: []string{`"Acknowledge"`, `"确认"`}, // C34: never acknowledged from card
		},
		{
			name: "alert_card_open",
			render: func(loc feishu.Locale) feishu.Card {
				return feishu.RenderAlertCard(loc, links, feishu.AlertCardData{
					AlertID:      "alr_01",
					Kind:         "hub_memory_pressure",
					Severity:     "critical",
					Subject:      "Swap usage elevated",
					Source:       "mempressure",
					FirstSeen:    now.Add(-5 * time.Minute),
					LastSeen:     now,
					Count:        3,
					RoutedToName: "Ada",
				})
			},
			mustEN: []string{"[Critical] Hub memory pressure", "×3 in 30 min", "Acknowledge", "Open in Guild Hall", `"alert.ack"`},
			mustZH: []string{"[严重] 中枢内存压力", "30 分钟内 ×3", "确认", "在 Guild Hall 中打开", `"alert.ack"`},
		},
		{
			name: "alert_card_acked",
			render: func(loc feishu.Locale) feishu.Card {
				return feishu.RenderAlertCard(loc, links, feishu.AlertCardData{
					AlertID:      "alr_01",
					Kind:         "hub_memory_pressure",
					Severity:     "critical",
					Subject:      "Swap usage elevated",
					Source:       "mempressure",
					FirstSeen:    now.Add(-5 * time.Minute),
					LastSeen:     now,
					Count:        3,
					RoutedToName: "Ada",
					AckedByID:    "mem_ada",
					AckedByName:  "Ada",
					AckedAt:      now,
				})
			},
			mustEN:    []string{"Acknowledged by Ada", "Open in Guild Hall"},
			mustZH:    []string{"Ada 于", "确认", "在 Guild Hall 中打开"},
			forbidAll: []string{`"alert.ack"`}, // Acknowledge button removed once acked
		},
	}

	ctx := context.Background()
	for _, tc := range cases {
		for _, loc := range feishu.AllLocales() {
			t.Run(tc.name+"_"+string(loc), func(t *testing.T) {
				card := tc.render(loc)
				raw, err := card.MarshalFilteredJSON(client.Filter())
				if err != nil {
					t.Fatalf("MarshalFilteredJSON: %v", err)
				}
				if err := feishu.ValidateCardJSON(raw); err != nil {
					t.Fatalf("ValidateCardJSON failed: %v\njson=%s", err, string(raw))
				}
				if !utf8.Valid(raw) {
					t.Fatalf("rendered card JSON is not valid UTF-8")
				}
				assertNoHardcodedWindowTime(t, tc.name+"_"+string(loc), string(raw))

				// Verify every rendered card is valid JSON accepted by FakeFeishu.
				resp, err := client.SendCard(ctx, "open_id", "ou_user_1", card, "")
				if err != nil {
					t.Fatalf("SendCard to FakeFeishu failed: %v", err)
				}
				if resp.MessageID == "" {
					t.Fatalf("FakeFeishu returned empty message_id")
				}

				// Verify locale-specific expected text.
				must := tc.mustEN
				if loc == feishu.LocaleZhHans {
					must = tc.mustZH
				}
				s := string(raw)
				for _, want := range must {
					if !strings.Contains(s, want) {
						t.Errorf("card %s (%s) missing %q; json=%s", tc.name, loc, want, s)
					}
				}
				for _, forbid := range tc.forbidAll {
					if strings.Contains(s, forbid) {
						t.Errorf("card %s (%s) contains forbidden %q; json=%s", tc.name, loc, forbid, s)
					}
				}
				// Verify JSON parses back cleanly as an object.
				var obj map[string]any
				if err := json.Unmarshal(raw, &obj); err != nil {
					t.Fatalf("unmarshal card JSON: %v", err)
				}
			})
		}
	}

	// Private thread card must always be refused (D2, C34).
	if _, err := feishu.RenderThreadStatusCard(feishu.LocaleEN, links, feishu.ThreadStatusCardData{
		ThreadID:  "thr_priv",
		Title:     "Secret notes",
		IsPrivate: true,
	}); !errors.Is(err, feishu.ErrPrivateThread) {
		t.Fatalf("expected ErrPrivateThread for private thread card, got %v", err)
	}
}

func assertNoHardcodedWindowTime(t *testing.T, label, s string) {
	t.Helper()
	for _, literal := range []string{"01:00", "05:00"} {
		if strings.Contains(s, literal) {
			t.Errorf("%s contains hardcoded exclusive window time %q: %q", label, literal, s)
		}
	}
}
