package privacy_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	connect "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/privacy"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

type publishedEvent struct {
	Topic   string
	Event   string
	Payload any
}

type capturePublisher struct {
	mu     sync.Mutex
	events []publishedEvent
}

func (p *capturePublisher) Publish(_ context.Context, topic, event string, payload any) error {
	p.mu.Lock()
	p.events = append(p.events, publishedEvent{Topic: topic, Event: event, Payload: payload})
	p.mu.Unlock()
	return nil
}

func (p *capturePublisher) snapshot() []publishedEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]publishedEvent(nil), p.events...)
}

type staticRoleChecker struct {
	admins map[string]bool
}

func (r staticRoleChecker) HasRole(_ context.Context, memberID string, role identity.Role, scope string) (bool, error) {
	if role != identity.RoleAdmin && role != identity.RoleSuperAdmin {
		return false, nil
	}
	if scope != "" && scope != identity.ScopeAll {
		return false, nil
	}
	return r.admins[memberID], nil
}

func openTestEnv(t *testing.T) (*store.Store, *audit.Log, *settings.Registry, *testkit.FakeClock) {
	t.Helper()
	ctx := context.Background()
	clk := testkit.NewClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))
	dir := t.TempDir()

	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	st, err := store.Open(ctx, store.Options{
		Path: filepath.Join(dir, "hub.db"),
		Now:  clk.Now,
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	alog, err := audit.Open(st, audit.Options{
		Dir: filepath.Join(dir, "audit"),
		Now: clk.Now,
	})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = alog.Close() })

	reg, err := settings.New(st, settings.Options{
		AuditLog: alog,
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("settings.New: %v", err)
	}
	return st, alog, reg, clk
}

func seedMember(t *testing.T, st *store.Store, id, openID, name, lang, status string) {
	t.Helper()
	if err := st.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.ExecContext(context.Background(),
			`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES (?, ?, ?, ?, ?)`,
			id, openID, name, lang, status,
		)
		return err
	}); err != nil {
		t.Fatalf("seedMember(%s): %v", id, err)
	}
}

func seedHubOwner(t *testing.T, st *store.Store, memberID string, since int64) {
	t.Helper()
	if err := st.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.ExecContext(context.Background(),
			`INSERT OR REPLACE INTO hub_owner (id, member_id, since) VALUES (1, ?, ?)`,
			memberID, since,
		)
		return err
	}); err != nil {
		t.Fatalf("seedHubOwner(%s): %v", memberID, err)
	}
}

func seedOnDutyPrimary(t *testing.T, st *store.Store, rosterID, slotID, memberID string, startsAt, endsAt int64) {
	t.Helper()
	if err := st.Tx(context.Background(), func(w *store.Writer) error {
		if _, err := w.ExecContext(context.Background(),
			`INSERT OR REPLACE INTO on_duty_roster (id, name, timezone, rotation, handoff_time, enabled)
			 VALUES (?, 'Primary Roster', 'hub_local', 'weekly', '09:00', 1)`,
			rosterID,
		); err != nil {
			return err
		}
		_, err := w.ExecContext(context.Background(),
			`INSERT INTO on_duty_slot (id, roster_id, member_id, kind, starts_at, ends_at)
			 VALUES (?, ?, ?, 'primary', ?, ?)`,
			slotID, rosterID, memberID, startsAt, endsAt,
		)
		return err
	}); err != nil {
		t.Fatalf("seedOnDutyPrimary: %v", err)
	}
}

func validV2Texts() (string, string) {
	en := "Guild Hall Privacy Notice Version 2: Guild Hall records active foreground time in 5-minute blocks, your prompts and messages (kept for {days} days), tasks, turns, builds, tokens and cost, and crash reports with app version, build number, platform, OS version, device class, stack trace, error code and time. You can turn crash reports off in Settings. Guild Hall never records keystrokes, screen content, activity outside Guild Hall, location, camera, microphone, or private-thread text in team views."
	zh := "Guild Hall 隐私说明第 2 版：Guild Hall 会为每个账号记录应用前台活跃时间（按 5 分钟为单位）、你发送的提示词和消息（保留 {days} 天）、发起的任务、轮次、构建、令牌用量与费用，以及崩溃报告（应用版本、构建号、平台、系统版本、设备类别、堆栈、错误码和时间）。你可以在设置中关闭崩溃报告。Guild Hall 从不记录按键、屏幕内容、应用以外的活动、位置、摄像头、麦克风，也不会把私有会话文字用于台账和仪表盘。"
	return en, zh
}

func TestDefaultNoticeSeedIdempotencyAndRendering(t *testing.T) {
	ctx := context.Background()
	st, alog, reg, clk := openTestEnv(t)

	// Confirm default v1 text rune bounds satisfy the 200..20,000 rule (privacy.proto / DP §2.3.1).
	if n := utf8.RuneCountInString(privacy.DefaultNoticeV1TextEN); n < privacy.MinNoticeTextRunes || n > privacy.MaxNoticeTextRunes {
		t.Fatalf("DefaultNoticeV1TextEN rune count = %d, want [%d,%d]", n, privacy.MinNoticeTextRunes, privacy.MaxNoticeTextRunes)
	}
	if n := utf8.RuneCountInString(privacy.DefaultNoticeV1TextZH); n < privacy.MinNoticeTextRunes || n > privacy.MaxNoticeTextRunes {
		t.Fatalf("DefaultNoticeV1TextZH rune count = %d, want [%d,%d]", n, privacy.MinNoticeTextRunes, privacy.MaxNoticeTextRunes)
	}

	svc, err := privacy.New(st, privacy.Options{
		Settings: reg,
		AuditLog: alog,
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("privacy.New: %v", err)
	}

	// Before any notice is seeded, NeedsPrivacyAck returns false (empty privacy_notice table).
	needs, err := svc.NeedsPrivacyAck(ctx, "mem_new")
	if err != nil || needs {
		t.Fatalf("NeedsPrivacyAck before seed = (%v, %v), want (false, nil)", needs, err)
	}

	// Seed with empty ownerID and empty hub_owner -> falls back to "system".
	n1, seeded, err := svc.EnsureDefaultNotice(ctx, "")
	if err != nil {
		t.Fatalf("EnsureDefaultNotice: %v", err)
	}
	if !seeded {
		t.Fatal("first EnsureDefaultNotice seeded = false, want true")
	}
	if n1.Version != 1 || n1.PublishedByID != "system" {
		t.Fatalf("seeded notice = %+v, want version=1 published_by=system", n1)
	}
	if n1.TemplateTextEN != privacy.DefaultNoticeV1TextEN || n1.TemplateTextZH != privacy.DefaultNoticeV1TextZH {
		t.Fatalf("stored templates do not match WP-185 step 5 exact strings")
	}
	if !strings.Contains(n1.TextEN, "kept for 180 days") || strings.Contains(n1.TextEN, "{days}") {
		t.Fatalf("rendered EN text = %q, want 180 days with no {days}", n1.TextEN)
	}
	if !strings.Contains(n1.TextZH, "保留 180 天") || strings.Contains(n1.TextZH, "{days}") {
		t.Fatalf("rendered ZH text = %q, want 180 天 with no {days}", n1.TextZH)
	}

	// Second call is strictly idempotent: returns seeded=false and does not overwrite published_by.
	n1Again, seeded2, err := svc.EnsureDefaultNotice(ctx, "mem_owner")
	if err != nil {
		t.Fatalf("second EnsureDefaultNotice: %v", err)
	}
	if seeded2 {
		t.Fatal("second EnsureDefaultNotice seeded = true, want false")
	}
	if n1Again.PublishedByID != "system" || n1Again.Version != 1 {
		t.Fatalf("second EnsureDefaultNotice mutated row: %+v", n1Again)
	}

	// Now NeedsPrivacyAck immediately returns true for an unacked member (cache updated on seed!).
	needs, err = svc.NeedsPrivacyAck(ctx, "mem_new")
	if err != nil || !needs {
		t.Fatalf("NeedsPrivacyAck after seed = (%v, %v), want (true, nil)", needs, err)
	}

	// Audit chain must verify cleanly.
	rep, err := audit.Verify(ctx, st)
	if err != nil || !rep.OK {
		t.Fatalf("audit.Verify = (%+v, %v), want OK", rep, err)
	}
}

func TestDefaultNoticeSeedUsesHubOwnerAttribution(t *testing.T) {
	ctx := context.Background()
	st, alog, reg, clk := openTestEnv(t)
	seedMember(t, st, "mem_owner", "ou_owner", "Owner Lin", "zh-Hans", "active")
	seedHubOwner(t, st, "mem_owner", clk.Now().UnixMilli())

	svc, err := privacy.New(st, privacy.Options{
		Settings: reg,
		AuditLog: alog,
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("privacy.New: %v", err)
	}

	// Passing empty ownerID automatically attributes v1 to hub_owner.
	n1, seeded, err := svc.EnsureDefaultNotice(ctx, "")
	if err != nil || !seeded {
		t.Fatalf("EnsureDefaultNotice = (%+v, %v, %v)", n1, seeded, err)
	}
	if n1.PublishedByID != "mem_owner" || n1.PublishedByName != "Owner Lin" {
		t.Fatalf("published_by = (%q, %q), want (mem_owner, Owner Lin)", n1.PublishedByID, n1.PublishedByName)
	}
}

func TestContactAdminAttributionOnDutyThenOwnerThenDefault(t *testing.T) {
	ctx := context.Background()
	st, alog, reg, clk := openTestEnv(t)
	seedMember(t, st, "mem_owner", "ou_owner", "Owner Wu", "zh-Hans", "active")
	seedMember(t, st, "mem_onduty", "ou_onduty", "OnDuty Zhou", "en", "active")
	seedMember(t, st, "mem_user", "ou_user", "Member Chen", "en", "active")

	svc, err := privacy.New(st, privacy.Options{
		Settings: reg,
		AuditLog: alog,
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("privacy.New: %v", err)
	}
	if _, _, err := svc.EnsureDefaultNotice(ctx, "mem_owner"); err != nil {
		t.Fatalf("EnsureDefaultNotice: %v", err)
	}

	// 1. Neither on-duty nor hub_owner configured -> default "Admin".
	view, err := svc.GetPrivacyNotice(ctx, "mem_user")
	if err != nil {
		t.Fatalf("GetPrivacyNotice: %v", err)
	}
	if view.ContactAdmin.Name != "Admin" || view.ContactAdmin.Source != privacy.ContactSourceDefault {
		t.Fatalf("ContactAdmin (none) = %+v, want default Admin", view.ContactAdmin)
	}

	// 2. Hub owner present, no on-duty slot -> hub owner.
	seedHubOwner(t, st, "mem_owner", clk.Now().UnixMilli())
	view, err = svc.GetPrivacyNotice(ctx, "mem_user")
	if err != nil {
		t.Fatalf("GetPrivacyNotice (owner): %v", err)
	}
	if view.ContactAdmin.Name != "Owner Wu" || view.ContactAdmin.MemberID != "mem_owner" || view.ContactAdmin.Source != privacy.ContactSourceHubOwner {
		t.Fatalf("ContactAdmin (owner) = %+v, want hub_owner Owner Wu", view.ContactAdmin)
	}

	// 3. Active on-duty primary slot -> on-duty primary wins over owner!
	nowMs := clk.Now().UnixMilli()
	seedOnDutyPrimary(t, st, "odr_1", "ods_1", "mem_onduty", nowMs-60_000, nowMs+3600_000)
	view, err = svc.GetPrivacyNotice(ctx, "mem_user")
	if err != nil {
		t.Fatalf("GetPrivacyNotice (on-duty): %v", err)
	}
	if view.ContactAdmin.Name != "OnDuty Zhou" || view.ContactAdmin.MemberID != "mem_onduty" || view.ContactAdmin.Source != privacy.ContactSourceOnDutyPrimary {
		t.Fatalf("ContactAdmin (on-duty) = %+v, want on_duty_primary OnDuty Zhou", view.ContactAdmin)
	}

	// 4. After slot expires -> falls back to hub owner automatically!
	clk.Advance(2 * time.Hour)
	view, err = svc.GetPrivacyNotice(ctx, "mem_user")
	if err != nil {
		t.Fatalf("GetPrivacyNotice (after slot): %v", err)
	}
	if view.ContactAdmin.Name != "Owner Wu" || view.ContactAdmin.Source != privacy.ContactSourceHubOwner {
		t.Fatalf("ContactAdmin (expired slot) = %+v, want hub_owner Owner Wu", view.ContactAdmin)
	}

	// 5. Injectable OnDutyResolver overrides SQLite query cleanly.
	svcInjected, err := privacy.New(st, privacy.Options{
		Settings: reg,
		OnDuty: privacy.OnDutyFunc(func(context.Context) (privacy.MemberRef, bool, error) {
			return privacy.MemberRef{MemberID: "mem_onduty", Name: "Injected Primary"}, true, nil
		}),
		Now: clk.Now,
	})
	if err != nil {
		t.Fatalf("privacy.New(injected): %v", err)
	}
	view, err = svcInjected.GetPrivacyNotice(ctx, "mem_user")
	if err != nil {
		t.Fatalf("GetPrivacyNotice (injected): %v", err)
	}
	if view.ContactAdmin.Name != "Injected Primary" || view.ContactAdmin.Source != privacy.ContactSourceOnDutyPrimary {
		t.Fatalf("ContactAdmin (injected) = %+v, want Injected Primary", view.ContactAdmin)
	}
}

func TestAckIdempotencyPublishValidationVersionConflictAndHistory(t *testing.T) {
	ctx := context.Background()
	st, alog, reg, clk := openTestEnv(t)
	pub := &capturePublisher{}

	seedMember(t, st, "mem_admin", "ou_admin", "Admin Alice", "en", "active")
	seedMember(t, st, "mem_dev", "ou_dev", "Dev Bob", "zh-Hans", "active")
	seedMember(t, st, "mem_inactive", "ou_inact", "Former Carol", "en", "deactivated")

	svc, err := privacy.New(st, privacy.Options{
		Settings:    reg,
		AuditLog:    alog,
		Publisher:   pub,
		RoleChecker: staticRoleChecker{admins: map[string]bool{"mem_admin": true}},
		Now:         clk.Now,
	})
	if err != nil {
		t.Fatalf("privacy.New: %v", err)
	}
	if _, _, err := svc.EnsureDefaultNotice(ctx, "mem_admin"); err != nil {
		t.Fatalf("EnsureDefaultNotice: %v", err)
	}

	// Ack with wrong version (v2 when only v1 exists) -> invalid_argument.
	if _, err := svc.AckPrivacyNotice(ctx, privacy.AckInput{
		MemberID: "mem_dev", Version: 2, Client: "macos 1.0", DeviceID: "dev_1",
	}); !errors.Is(err, privacy.ErrInvalidArgument) {
		t.Fatalf("AckPrivacyNotice(v2) err = %v, want ErrInvalidArgument", err)
	}

	// Ack v1 succeeds, writes 1 audit row, updates cache immediately, publishes on me:mem_dev & hub.
	ack1, err := svc.AckPrivacyNotice(ctx, privacy.AckInput{
		MemberID: "mem_dev", Version: 1, Client: "macos 1.4.0 (812)", DeviceID: "dev_mac_1",
	})
	if err != nil {
		t.Fatalf("AckPrivacyNotice(v1): %v", err)
	}
	if ack1.AlreadyAcked || ack1.Version != 1 || ack1.State.NeedsAck || ack1.State.AckedVersion != 1 {
		t.Fatalf("ack1 = %+v", ack1)
	}
	needs, err := svc.NeedsPrivacyAck(ctx, "mem_dev")
	if err != nil || needs {
		t.Fatalf("NeedsPrivacyAck after ack = (%v, %v), want (false, nil)", needs, err)
	}

	// Advance clock and ack v1 again -> idempotent, same timestamp, NO second audit row!
	clk.Advance(5 * time.Minute)
	ack1Repeat, err := svc.AckPrivacyNotice(ctx, privacy.AckInput{
		MemberID: "mem_dev", Version: 1, Client: "ios 1.4.0", DeviceID: "dev_ios_2",
	})
	if err != nil {
		t.Fatalf("AckPrivacyNotice repeat: %v", err)
	}
	if !ack1Repeat.AlreadyAcked || ack1Repeat.AckedAt != ack1.AckedAt || ack1Repeat.Client != "macos 1.4.0 (812)" {
		t.Fatalf("repeat ack mutated record: got %+v, original %+v", ack1Repeat, ack1)
	}

	// Verify exactly ONE privacy.acked audit row exists for mem_dev v1.
	if cnt := countAuditAction(t, st, privacy.AuditActionAcked); cnt != 1 {
		t.Fatalf("privacy.acked audit count = %d, want 1", cnt)
	}

	// PublishPrivacyNotice validation checks:
	enV2, zhV2 := validV2Texts()
	// 1. Non-admin refused with permission_denied/role.
	if _, err := svc.PublishPrivacyNotice(ctx, privacy.PublishInput{
		ActorID: "mem_dev", TextEN: enV2, TextZH: zhV2, BasedOnVersion: 1,
	}); !errors.Is(err, privacy.ErrRoleDenied) || privacy.ReasonOf(err) != privacy.ReasonRole {
		t.Fatalf("non-admin publish err = %v, want ErrRoleDenied", err)
	}
	// 2. Missing text_zh or text_en refused with invalid_argument.
	if _, err := svc.PublishPrivacyNotice(ctx, privacy.PublishInput{
		ActorID: "mem_admin", TextEN: enV2, TextZH: "", BasedOnVersion: 1,
	}); !errors.Is(err, privacy.ErrInvalidArgument) {
		t.Fatalf("missing zh publish err = %v, want ErrInvalidArgument", err)
	}
	if _, err := svc.PublishPrivacyNotice(ctx, privacy.PublishInput{
		ActorID: "mem_admin", TextEN: "too short", TextZH: zhV2, BasedOnVersion: 1,
	}); !errors.Is(err, privacy.ErrInvalidArgument) {
		t.Fatalf("short en publish err = %v, want ErrInvalidArgument", err)
	}
	// 3. Too long (> 20,000 runes) refused with invalid_argument.
	if _, err := svc.PublishPrivacyNotice(ctx, privacy.PublishInput{
		ActorID: "mem_admin", TextEN: strings.Repeat("a", 20_001), TextZH: zhV2, BasedOnVersion: 1,
	}); !errors.Is(err, privacy.ErrInvalidArgument) {
		t.Fatalf("too long en publish err = %v, want ErrInvalidArgument", err)
	}
	// 4. Stale / mismatched based_on_version -> aborted/version_conflict carrying current PrivacyNotice!
	_, err = svc.PublishPrivacyNotice(ctx, privacy.PublishInput{
		ActorID: "mem_admin", TextEN: enV2, TextZH: zhV2, BasedOnVersion: 99,
	})
	if !errors.Is(err, privacy.ErrVersionConflict) || privacy.ReasonOf(err) != privacy.ReasonVersionConflict {
		t.Fatalf("conflict publish err = %v, want ErrVersionConflict", err)
	}
	ce := privacy.ToConnectError(err)
	if det, ok := api.ExtractErrorDetail(ce); !ok || connect.CodeOf(ce) != connect.CodeAborted || det.GetReason() != api.ReasonVersionConflict || det.GetCurrentEntityType() != "guildhall.v1.PrivacyNotice" {
		t.Fatalf("conflict connect error = %v, det = %+v", ce, det)
	} else {
		var curProto v1.PrivacyNotice
		if uerr := proto.Unmarshal(det.GetCurrentEntity(), &curProto); uerr != nil || curProto.GetVersion() != 1 {
			t.Fatalf("conflict CurrentEntity unmarshal = (%+v, %v), want v1", &curProto, uerr)
		}
	}

	// 5. Valid publish v2 by admin succeeds!
	pubRes, err := svc.PublishPrivacyNotice(ctx, privacy.PublishInput{
		ActorID: "mem_admin", TextEN: enV2, TextZH: zhV2, BasedOnVersion: 1,
	})
	if err != nil {
		t.Fatalf("PublishPrivacyNotice(v2): %v", err)
	}
	if pubRes.Notice.Version != 2 {
		t.Fatalf("published version = %d, want 2", pubRes.Notice.Version)
	}

	// Cache is immediately invalidated/bumped -> mem_dev needs ack again!
	needs, err = svc.NeedsPrivacyAck(ctx, "mem_dev")
	if err != nil || !needs {
		t.Fatalf("NeedsPrivacyAck after v2 publish = (%v, %v), want (true, nil)", needs, err)
	}

	// Verify hub and active me:* topics received privacy.notice_published v2.
	events := pub.snapshot()
	var sawHubV2, sawMeDevV2, sawMeAdminV2, sawInactive bool
	for _, ev := range events {
		if ev.Event == privacy.EventNoticePublished {
			if p, ok := ev.Payload.(*v1.PrivacyNoticePublished); ok && p.GetVersion() == 2 {
				switch ev.Topic {
				case "hub":
					sawHubV2 = true
				case "me:mem_dev":
					sawMeDevV2 = true
				case "me:mem_admin":
					sawMeAdminV2 = true
				case "me:mem_inactive":
					sawInactive = true
				}
			}
		}
	}
	if !sawHubV2 || !sawMeDevV2 || !sawMeAdminV2 || sawInactive {
		t.Fatalf("notice_published fanout hub=%v me_dev=%v me_admin=%v inactive=%v", sawHubV2, sawMeDevV2, sawMeAdminV2, sawInactive)
	}

	// ListPrivacyNoticeVersions preserves both v2 and v1 + v1 acks + unacked active members!
	versions, err := svc.ListPrivacyNoticeVersions(ctx)
	if err != nil {
		t.Fatalf("ListPrivacyNoticeVersions: %v", err)
	}
	if len(versions) != 2 {
		t.Fatalf("len(versions) = %d, want 2", len(versions))
	}
	if versions[0].Notice.Version != 2 || versions[0].AckedCount != 0 || versions[0].ActiveMemberCount != 2 || len(versions[0].UnackedMembers) != 2 {
		t.Fatalf("v2 summary = %+v, want 0/2 acked, 2 unacked", versions[0])
	}
	if versions[1].Notice.Version != 1 || versions[1].AckedCount != 1 || versions[1].ActiveAckedCount != 1 || len(versions[1].UnackedMembers) != 1 || versions[1].UnackedMembers[0].MemberID != "mem_admin" {
		t.Fatalf("v1 summary = %+v, want 1/2 acked (mem_dev), 1 unacked (mem_admin)", versions[1])
	}

	// Verify v1 ack row untouched in DB.
	v1Acks, err := svc.ListVersionAcks(ctx, 1)
	if err != nil || len(v1Acks) != 1 || v1Acks[0].MemberID != "mem_dev" {
		t.Fatalf("v1 acks = (%+v, %v), want 1 ack for mem_dev", v1Acks, err)
	}

	// Audit chain intact across seed, ack, and v2 publish!
	rep, err := audit.Verify(ctx, st)
	if err != nil || !rep.OK {
		t.Fatalf("audit.Verify = (%+v, %v), want OK", rep, err)
	}
}

func TestWhatIsRecordedCardReflectsLiveSettings(t *testing.T) {
	ctx := context.Background()
	st, alog, reg, clk := openTestEnv(t)
	seedMember(t, st, "mem_admin", "ou_admin", "Admin Alice", "en", "active")
	seedMember(t, st, "mem_user", "ou_user", "User Bob", "zh-Hans", "active")
	seedHubOwner(t, st, "mem_admin", clk.Now().UnixMilli())

	svc, err := privacy.New(st, privacy.Options{
		Settings: reg,
		AuditLog: alog,
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("privacy.New: %v", err)
	}
	if _, _, err := svc.EnsureDefaultNotice(ctx, "mem_admin"); err != nil {
		t.Fatalf("EnsureDefaultNotice: %v", err)
	}

	// 1. Fresh hub defaults: active_time=true, retention=180, crash_reports=true, no Q17 banner!
	view, err := svc.GetPrivacyNotice(ctx, "mem_user")
	if err != nil {
		t.Fatalf("GetPrivacyNotice: %v", err)
	}
	if !view.Settings.ActiveTimeEnabled || view.Settings.PromptRetentionDays != 180 || !view.Settings.CrashReportsEnabled || !view.Settings.EffectiveCrashReports {
		t.Fatalf("fresh settings snapshot = %+v, want active=true days=180 crash=true", view.Settings)
	}
	if view.Card.ShowQ17PendingBanner {
		t.Fatal("ShowQ17PendingBanner = true, must always be false in v6")
	}
	if view.Card.TitleEN != "What is recorded / never recorded" || view.Card.TitleZH != "记录哪些内容 / 从不记录哪些内容" {
		t.Fatalf("card title = (%q, %q)", view.Card.TitleEN, view.Card.TitleZH)
	}
	if !strings.Contains(view.Card.Recorded[0].TextEN, "5-minute blocks") || !view.Card.Recorded[0].Active {
		t.Fatalf("active time item = %+v", view.Card.Recorded[0])
	}
	if !strings.Contains(view.Card.Recorded[1].TextEN, "180 days") || !strings.Contains(view.Card.Recorded[1].TextZH, "180 天") {
		t.Fatalf("prompts item = %+v, want 180", view.Card.Recorded[1])
	}
	if len(view.Card.NeverRecorded) != 6 {
		t.Fatalf("len(NeverRecorded) = %d, want 6", len(view.Card.NeverRecorded))
	}

	// 2. Change prompt retention 180 -> 90, turn active_time OFF, turn crash_reports OFF via internal/settings!
	if _, err := reg.Set(ctx, settings.SetInput{
		Key:       settings.KeyPromptRetentionDays,
		ValueJSON: "90",
		ActorID:   "mem_admin",
		Roles:     []identity.Role{identity.RoleAdmin},
		Confirm:   true,
	}); err != nil {
		t.Fatalf("Set(prompt_retention_days=90): %v", err)
	}
	if _, err := reg.Set(ctx, settings.SetInput{
		Key:       settings.KeyActiveTimeEnabled,
		ValueJSON: "false",
		ActorID:   "mem_admin",
		Roles:     []identity.Role{identity.RoleAdmin},
		Confirm:   true,
	}); err != nil {
		t.Fatalf("Set(active_time=false): %v", err)
	}
	if _, err := reg.Set(ctx, settings.SetInput{
		Key:       settings.KeyCrashReportsEnabled,
		ValueJSON: "false",
		ActorID:   "mem_admin",
		Roles:     []identity.Role{identity.RoleAdmin},
		Confirm:   true,
	}); err != nil {
		t.Fatalf("Set(crash_reports=false): %v", err)
	}

	// Immediately reflected on next GetPrivacyNotice AND BuildWhatIsRecordedCard!
	view2, err := svc.GetPrivacyNotice(ctx, "mem_user")
	if err != nil {
		t.Fatalf("GetPrivacyNotice after updates: %v", err)
	}
	if !strings.Contains(view2.Notice.TextEN, "kept for 90 days") || !strings.Contains(view2.Notice.TextZH, "保留 90 天") {
		t.Fatalf("live rendered notice did not reflect 90 days: EN=%q ZH=%q", view2.Notice.TextEN, view2.Notice.TextZH)
	}
	if view2.Notice.TemplateTextEN != privacy.DefaultNoticeV1TextEN {
		t.Fatal("stored template should keep {days} placeholder intact")
	}
	if view2.Card.ActiveTimeEnabled || view2.Card.Recorded[0].Key != "privacy.card.activeTimeOff" || view2.Card.Recorded[0].Active {
		t.Fatalf("active time off card item = %+v", view2.Card.Recorded[0])
	}
	if view2.Card.PromptRetentionDays != 90 || !strings.Contains(view2.Card.Recorded[1].TextEN, "90 days") || !strings.Contains(view2.Card.Recorded[1].TextZH, "90 天") {
		t.Fatalf("prompts card item = %+v, want 90", view2.Card.Recorded[1])
	}
	if view2.Card.CrashReportsAdminEnabled || view2.Card.CrashReportsEffective || view2.Card.Recorded[3].Key != "settings.privacy.crashDisabled" {
		t.Fatalf("crash reports off card item = %+v", view2.Card.Recorded[3])
	}

	// 3. Turn admin crash_reports back ON, then member opts out (`me.crash_reports = false`):
	//    admin switch stays true, effective becomes false, card shows opt-out state!
	if _, err := reg.Set(ctx, settings.SetInput{
		Key:       settings.KeyCrashReportsEnabled,
		ValueJSON: "true",
		ActorID:   "mem_admin",
		Roles:     []identity.Role{identity.RoleAdmin},
		Confirm:   true,
	}); err != nil {
		t.Fatalf("Set(crash_reports=true): %v", err)
	}
	if _, err := reg.SetMember(ctx, settings.SetMemberInput{
		MemberID:  "mem_user",
		Key:       settings.KeyMeCrashReports,
		ValueJSON: "false",
	}); err != nil {
		t.Fatalf("SetMember(me.crash_reports=false): %v", err)
	}
	cardOptOut, err := svc.BuildWhatIsRecordedCard(ctx, "mem_user")
	if err != nil {
		t.Fatalf("BuildWhatIsRecordedCard: %v", err)
	}
	if !cardOptOut.CrashReportsAdminEnabled || cardOptOut.CrashReportsMemberEnabled || cardOptOut.CrashReportsEffective {
		t.Fatalf("member opt-out card = %+v, want admin=true member=false effective=false", cardOptOut)
	}
	if cardOptOut.Recorded[3].Key != "privacy.card.crash" || cardOptOut.Recorded[3].Active {
		t.Fatalf("member opt-out crash item = %+v, want privacy.card.crash Active=false", cardOptOut.Recorded[3])
	}
}

func TestRestartPrimesCacheAndHistoricalVersionLookup(t *testing.T) {
	ctx := context.Background()
	st, alog, reg, clk := openTestEnv(t)
	seedMember(t, st, "mem_admin", "ou_admin", "Admin", "en", "active")
	seedMember(t, st, "mem_a", "ou_a", "Alice", "en", "active")
	seedMember(t, st, "mem_b", "ou_b", "Bob", "zh-Hans", "active")

	svc1, err := privacy.New(st, privacy.Options{
		Settings:    reg,
		AuditLog:    alog,
		RoleChecker: staticRoleChecker{admins: map[string]bool{"mem_admin": true}},
		Now:         clk.Now,
	})
	if err != nil {
		t.Fatalf("privacy.New #1: %v", err)
	}
	if _, _, err := svc1.EnsureDefaultNotice(ctx, "mem_admin"); err != nil {
		t.Fatalf("EnsureDefaultNotice: %v", err)
	}
	ackA, err := svc1.AckPrivacyNotice(ctx, privacy.AckInput{
		MemberID: "mem_a", Version: 1, Client: "macos 1.0", DeviceID: "dev_a",
	})
	if err != nil {
		t.Fatalf("AckPrivacyNotice(mem_a, v1): %v", err)
	}

	// Simulate hub restart with a brand new Service instance against the same SQLite store.
	svc2, err := privacy.New(st, privacy.Options{
		Settings:    reg,
		AuditLog:    alog,
		RoleChecker: staticRoleChecker{admins: map[string]bool{"mem_admin": true}},
		Now:         clk.Now,
	})
	if err != nil {
		t.Fatalf("privacy.New #2: %v", err)
	}

	if ok, err := svc2.HasAckedCurrent(ctx, "mem_a"); err != nil || !ok {
		t.Fatalf("after restart HasAckedCurrent(mem_a) = (%v, %v), want (true, nil)", ok, err)
	}
	if needs, err := svc2.NeedsAck(ctx, "mem_b"); err != nil || !needs {
		t.Fatalf("after restart NeedsAck(mem_b) = (%v, %v), want (true, nil)", needs, err)
	}
	stA, err := svc2.PrivacyState(ctx, "mem_a")
	if err != nil || stA.CurrentVersion != 1 || stA.AckedVersion != 1 || stA.NeedsAck {
		t.Fatalf("PrivacyState(mem_a) = (%+v, %v), want 1/1/false", stA, err)
	}

	// Publish v2, then verify historical lookup of v1 still shows mem_a's v1 AckedAt while AckRequired is true!
	enV2, zhV2 := validV2Texts()
	if _, err := svc2.PublishPrivacyNotice(ctx, privacy.PublishInput{
		ActorID: "mem_admin", TextEN: enV2, TextZH: zhV2, BasedOnVersion: 1,
	}); err != nil {
		t.Fatalf("PublishPrivacyNotice(v2): %v", err)
	}
	v1View, err := svc2.GetPrivacyNoticeVersion(ctx, "mem_a", 1)
	if err != nil {
		t.Fatalf("GetPrivacyNoticeVersion(v1): %v", err)
	}
	if v1View.Notice.Version != 1 || v1View.CurrentVersion != 2 || v1View.AckedVersion != 1 || !v1View.AckRequired {
		t.Fatalf("historical v1 view = %+v", v1View)
	}
	if v1View.AckedAt == nil || *v1View.AckedAt != ackA.AckedAt {
		t.Fatalf("historical v1 AckedAt = %v, want %d", v1View.AckedAt, ackA.AckedAt)
	}
	if _, err := svc2.GetPrivacyNoticeVersion(ctx, "mem_a", 42); !errors.Is(err, privacy.ErrNotFound) {
		t.Fatalf("missing version err = %v, want ErrNotFound", err)
	}
}

func TestFeishuPrivacyCardBilingualAndRelayGuard(t *testing.T) {
	ctx := context.Background()
	st, alog, reg, clk := openTestEnv(t)
	seedMember(t, st, "mem_en", "ou_en", "Alice EN", "en", "active")
	seedMember(t, st, "mem_zh", "ou_zh", "Bob ZH", "zh-Hans", "active")

	// 1. Validate FeishuPrivacyCard for en, zh-Hans, and legacy zh-CN normalization (R22).
	cases := []struct {
		locale     string
		wantPrompt string
	}{
		{"en", "Open Guild Hall to read the privacy notice first."},
		{"en-US", "Open Guild Hall to read the privacy notice first."},
		{"zh-Hans", "请先打开 Guild Hall 阅读隐私说明。"},
		{"zh-CN", "请先打开 Guild Hall 阅读隐私说明。"},
		{"", "请先打开 Guild Hall 阅读隐私说明。"},
	}
	for _, tc := range cases {
		card := privacy.FeishuPrivacyCard(tc.locale)
		raw, err := card.MarshalFilteredJSON(nil)
		if err != nil {
			t.Fatalf("MarshalFilteredJSON(%q): %v", tc.locale, err)
		}
		if err := feishu.ValidateCardJSON(raw); err != nil {
			t.Fatalf("ValidateCardJSON(%q): %v", tc.locale, err)
		}
		if !strings.Contains(string(raw), tc.wantPrompt) {
			t.Fatalf("card(%q) JSON missing exact prompt %q: %s", tc.locale, tc.wantPrompt, string(raw))
		}
		// Must NEVER contain an interactive callback value button (in-app ack only, C34).
		var parsed map[string]any
		_ = json.Unmarshal(raw, &parsed)
		if strings.Contains(string(raw), `"value"`) {
			t.Fatalf("card(%q) must not carry callback action value button: %s", tc.locale, string(raw))
		}
	}

	// 2. FeishuRelayGuard blocks unacked member, sends localized card, and relays after ack!
	svc, err := privacy.New(st, privacy.Options{
		Settings:  reg,
		AuditLog:  alog,
		DeepLinks: feishu.DeepLinkConfig{NativeScheme: "guildhall", H5BaseURL: "https://hub.ts.net"},
		Now:       clk.Now,
	})
	if err != nil {
		t.Fatalf("privacy.New: %v", err)
	}
	if _, _, err := svc.EnsureDefaultNotice(ctx, "system"); err != nil {
		t.Fatalf("EnsureDefaultNotice: %v", err)
	}

	var relayed []feishu.RelayMessageInput
	var sentCards []feishu.Card
	nextRelay := &captureThreadRelay{fn: func(_ context.Context, in feishu.RelayMessageInput) error {
		relayed = append(relayed, in)
		return nil
	}}
	guard := privacy.NewFeishuRelayGuard(svc, nextRelay, privacy.FeishuCardSenderFunc(func(_ context.Context, _ feishu.RelayMessageInput, card feishu.Card) error {
		sentCards = append(sentCards, card)
		return nil
	}))

	// Unacked zh-Hans member -> blocked, bot card sent in zh-Hans, relay NOT invoked.
	if err := guard.RelayMessage(ctx, feishu.RelayMessageInput{
		ThreadID: "thr_1", ProjectID: "prj_1", MemberID: "mem_zh", Text: "hello",
	}); err != nil {
		t.Fatalf("RelayMessage blocked with sender: %v", err)
	}
	if len(relayed) != 0 || len(sentCards) != 1 {
		t.Fatalf("blocked zh: relayed=%d sentCards=%d, want 0 and 1", len(relayed), len(sentCards))
	}
	rawCard, _ := json.Marshal(sentCards[0])
	if !strings.Contains(string(rawCard), privacy.FeishuPrivacyPromptZH) {
		t.Fatalf("expected zh-Hans prompt in sent card: %s", string(rawCard))
	}

	// Guard without sender returns canonical ErrPrivacyAckRequired.
	guardNoSender := privacy.NewFeishuRelayGuard(svc, nextRelay, nil)
	if err := guardNoSender.RelayMessage(ctx, feishu.RelayMessageInput{
		ThreadID: "thr_1", MemberID: "mem_en", Text: "hello",
	}); !errors.Is(err, privacy.ErrPrivacyAckRequired) || privacy.ReasonOf(err) != api.ReasonPrivacyAckRequired {
		t.Fatalf("guard without sender err = %v, want ErrPrivacyAckRequired", err)
	}

	// After mem_zh acknowledges v1, Feishu message relays normally!
	if _, err := svc.AckPrivacyNotice(ctx, privacy.AckInput{
		MemberID: "mem_zh", Version: 1, Client: "h5 1.0", DeviceID: "dev_h5",
	}); err != nil {
		t.Fatalf("AckPrivacyNotice: %v", err)
	}
	if err := guard.RelayMessage(ctx, feishu.RelayMessageInput{
		ThreadID: "thr_1", ProjectID: "prj_1", MemberID: "mem_zh", Text: "now allowed",
	}); err != nil {
		t.Fatalf("RelayMessage after ack: %v", err)
	}
	if len(relayed) != 1 || relayed[0].Text != "now allowed" {
		t.Fatalf("relayed after ack = %+v, want 1 message", relayed)
	}
}

type captureThreadRelay struct {
	fn func(ctx context.Context, in feishu.RelayMessageInput) error
}

func (c *captureThreadRelay) RelayMessage(ctx context.Context, in feishu.RelayMessageInput) error {
	return c.fn(ctx, in)
}

func TestConcurrentGateChecksAckAndPublishRaceFree(t *testing.T) {
	ctx := context.Background()
	st, alog, reg, clk := openTestEnv(t)
	seedMember(t, st, "mem_admin", "ou_admin", "Admin", "en", "active")
	seedMember(t, st, "mem_m1", "ou_m1", "M1", "en", "active")
	seedMember(t, st, "mem_m2", "ou_m2", "M2", "zh-Hans", "active")

	svc, err := privacy.New(st, privacy.Options{
		Settings:    reg,
		AuditLog:    alog,
		RoleChecker: staticRoleChecker{admins: map[string]bool{"mem_admin": true}},
		Now:         clk.Now,
	})
	if err != nil {
		t.Fatalf("privacy.New: %v", err)
	}
	if _, _, err := svc.EnsureDefaultNotice(ctx, "mem_admin"); err != nil {
		t.Fatalf("EnsureDefaultNotice: %v", err)
	}

	enV2, zhV2 := validV2Texts()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			mid := "mem_m1"
			if idx%2 == 1 {
				mid = "mem_m2"
			}
			for j := 0; j < 15; j++ {
				_, _ = svc.NeedsPrivacyAck(ctx, mid)
				_, _ = svc.GetPrivacyNotice(ctx, mid)
				if j == 5 {
					_, _ = svc.AckPrivacyNotice(ctx, privacy.AckInput{
						MemberID: mid, Version: 1, Client: "macos 1.0", DeviceID: "dev",
					})
				}
			}
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = svc.PublishPrivacyNotice(ctx, privacy.PublishInput{
			ActorID: "mem_admin", TextEN: enV2, TextZH: zhV2, BasedOnVersion: 1,
		})
	}()
	wg.Wait()

	// After v2 published, unacked members for v2 must need ack again!
	needs, err := svc.NeedsPrivacyAck(ctx, "mem_m1")
	if err != nil || !needs {
		t.Fatalf("NeedsPrivacyAck(mem_m1) after concurrent v2 publish = (%v, %v), want (true, nil)", needs, err)
	}
	svc.InvalidateCache()
	needs2, err := svc.NeedsPrivacyAck(ctx, "mem_m1")
	if err != nil || !needs2 {
		t.Fatalf("NeedsPrivacyAck after InvalidateCache = (%v, %v), want (true, nil)", needs2, err)
	}
}

func countAuditAction(t *testing.T, st *store.Store, action string) int {
	t.Helper()
	var count int
	if err := st.Read(context.Background(), func(r *store.Reader) error {
		return r.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM audit WHERE action = ?`, action).Scan(&count)
	}); err != nil {
		t.Fatalf("countAuditAction(%s): %v", action, err)
	}
	return count
}
