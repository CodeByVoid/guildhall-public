package privacy

import (
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

// Default bilingual notice version 1 templates from Dev Plan §22 WP-185 step 5 (R22, R38).
// Stored verbatim with `{days}` in `privacy_notice` version 1 and dynamically rendered on read
// with the live `privacy.prompt_retention_days` setting (default 180).
const (
	DefaultNoticeV1TextEN = "Guild Hall records, for each account: the time the Guild Hall app is open and in the foreground (active time); the prompts and messages you send, kept for {days} days; and, if the app crashes, a crash report with the app version, build number, platform, OS version, device class, stack trace, error code and time. You can turn crash reports off in Settings. Guild Hall never records: keystrokes, screen content, activity outside the Guild Hall app, location, camera or microphone, or the text of private threads for ledgers and dashboards."
	DefaultNoticeV1TextZH = "Guild Hall 会为每个账号记录：Guild Hall 应用处于打开并在前台的时间（活跃时间）；你发送的提示词和消息，保留 {days} 天；以及应用崩溃时的崩溃报告，内容为应用版本、构建号、平台、系统版本、设备类别、堆栈、错误码和时间。你可以在设置中关闭崩溃报告。Guild Hall 从不记录：按键、屏幕内容、Guild Hall 应用以外的活动、位置、摄像头或麦克风，也不会把私有会话的文字用于台账和仪表盘。"
)

// Notice text validation bounds from Dev Plan §2.3.1 and contracts/proto/guildhall/v1/privacy.proto.
const (
	MinNoticeTextRunes = 200
	MaxNoticeTextRunes = 20_000

	DefaultPromptRetentionDays      = 180
	DefaultDiagnosticsRetentionDays = 90
	DefaultContactAdminName         = "Admin"
)

// ContactAdminSource indicates where the contact admin attribution came from.
const (
	ContactSourceOnDutyPrimary = "on_duty_primary"
	ContactSourceHubOwner      = "hub_owner"
	ContactSourceDefault       = "default"
)

// Audit action names and stream event names (Dev Plan §2.3.1, §2.4, Master Plan 16.3, R38, R53).
const (
	AuditActionAcked           = "privacy.acked"
	AuditActionNoticePublished = "privacy.notice_published"

	EventNoticePublished = "privacy.notice_published"
	EventAcked           = "privacy.acked"

	PermissionPrivacyPublish = "privacy.publish"
)

// MemberRef identifies a Guild Hall member by ID and display name.
type MemberRef struct {
	MemberID string
	Name     string
}

// ToProto converts MemberRef to *guildhallv1.MemberRef.
func (m MemberRef) ToProto() *v1.MemberRef {
	if m.MemberID == "" && m.Name == "" {
		return nil
	}
	return &v1.MemberRef{
		MemberId: m.MemberID,
		Name:     m.Name,
	}
}

// Notice is one published version of the privacy notice, carrying both the raw stored template
// (preserving `{days}`) and the live-rendered bilingual texts with current prompt retention.
type Notice struct {
	Version         int32
	TemplateTextEN  string
	TemplateTextZH  string
	TextEN          string // rendered with current privacy.prompt_retention_days
	TextZH          string // rendered with current privacy.prompt_retention_days (zh-Hans, R22)
	PublishedAt     int64
	PublishedByID   string
	PublishedByName string
}

// ToProto converts Notice to *guildhallv1.PrivacyNotice using the live-rendered bilingual texts.
func (n Notice) ToProto() *v1.PrivacyNotice {
	pubName := n.PublishedByName
	if pubName == "" {
		pubName = n.PublishedByID
	}
	return &v1.PrivacyNotice{
		Version:     n.Version,
		TextEn:      n.TextEN,
		TextZh:      n.TextZH,
		PublishedAt: n.PublishedAt,
		PublishedBy: &v1.MemberRef{
			MemberId: n.PublishedByID,
			Name:     pubName,
		},
	}
}

// State is a member's privacy notice acknowledgement state (Dev Plan §2.2 step 8, common.proto PrivacyState).
type State struct {
	CurrentVersion int32
	AckedVersion   int32
	NeedsAck       bool
}

// ToProto converts State to *guildhallv1.PrivacyState.
func (s State) ToProto() *v1.PrivacyState {
	return &v1.PrivacyState{
		CurrentVersion: s.CurrentVersion,
		AckedVersion:   s.AckedVersion,
	}
}

// SettingsSnapshot is the live privacy & diagnostics configuration read through internal/settings.
type SettingsSnapshot struct {
	ActiveTimeEnabled        bool // privacy.active_time.enabled (default true, Q17)
	PromptRetentionDays      int  // privacy.prompt_retention_days (default 180)
	CrashReportsEnabled      bool // diagnostics.crash_reports.enabled (admin master switch, default true)
	DiagnosticsRetentionDays int  // diagnostics.retention_days (default 90)
	MemberCrashReports       bool // me.crash_reports (member switch, default true)
	EffectiveCrashReports    bool // CrashReportsEnabled && MemberCrashReports
}

// ContactAdmin identifies the person named in "Questions? Contact {admin}" (WP-185 step 4).
type ContactAdmin struct {
	MemberID string
	Name     string
	Source   string // "on_duty_primary", "hub_owner", or "default"
}

// NoticeView is the complete response returned by Service.GetPrivacyNotice / GetPrivacyNoticeVersion,
// bundling the notice (template + live-rendered), ack state, live settings, contact admin, and
// the permanent "What is recorded / never recorded" card payload.
type NoticeView struct {
	Notice         Notice
	CurrentVersion int32
	AckedVersion   int32
	AckedAt        *int64 // when the caller acknowledged Notice.Version, if they did
	AckRequired    bool   // true when CurrentVersion > 0 && AckedVersion < CurrentVersion
	Settings       SettingsSnapshot
	ContactAdmin   ContactAdmin
	Card           WhatIsRecordedCard
}

// ToProto converts NoticeView to *guildhallv1.GetPrivacyNoticeResponse.
func (v NoticeView) ToProto() *v1.GetPrivacyNoticeResponse {
	resp := &v1.GetPrivacyNoticeResponse{
		Notice:           v.Notice.ToProto(),
		ContactAdminName: v.ContactAdmin.Name,
	}
	if v.AckedAt != nil {
		resp.AckedAt = proto.Int64(*v.AckedAt)
	}
	return resp
}

// AckInput specifies a member's acknowledgement of the current privacy notice version.
type AckInput struct {
	MemberID string
	Version  int32
	Client   string // platform and app version, e.g. "macos 1.4.0 (812)"
	DeviceID string
}

// AckResult is returned by Service.AckPrivacyNotice.
type AckResult struct {
	Version      int32
	AckedAt      int64
	Client       string
	DeviceID     string
	AlreadyAcked bool // true on idempotent repeat (no duplicate audit row written)
	State        State
}

// ToProto converts AckResult to *guildhallv1.AckPrivacyNoticeResponse.
func (r AckResult) ToProto() *v1.AckPrivacyNoticeResponse {
	return &v1.AckPrivacyNoticeResponse{
		Version: r.Version,
		AckedAt: r.AckedAt,
		Privacy: r.State.ToProto(),
	}
}

// AckRecord is one persisted row in table `privacy_ack` enriched with member name.
type AckRecord struct {
	MemberID   string
	MemberName string
	Version    int32
	AckedAt    int64
	Client     string
	DeviceID   string
}

// PublishInput specifies an admin publication of a new privacy notice version.
type PublishInput struct {
	ActorID        string
	TextEN         string
	TextZH         string
	BasedOnVersion int32 // optional optimistic lock: when > 0, must equal current latest version
}

// PublishResult is returned by Service.PublishPrivacyNotice.
type PublishResult struct {
	Notice Notice
}

// NoticeVersionSummary summarizes one published privacy notice version and its acknowledgement
// coverage for P19 › Policies (Master Plan 16.3, WP-184 step 6, WP-185).
type NoticeVersionSummary struct {
	Notice            Notice
	AckedCount        int
	ActiveAckedCount  int
	ActiveMemberCount int
	UnackedMembers    []MemberRef
	Acks              []AckRecord
}

// CardItem is one structured line item in the "What is recorded / never recorded" card.
type CardItem struct {
	ID     string            `json:"id"`
	Key    string            `json:"key"`
	TextEN string            `json:"text_en"`
	TextZH string            `json:"text_zh"` // zh-Hans (R22)
	Params map[string]string `json:"params,omitempty"`
	Active bool              `json:"active"`
}

// WhatIsRecordedCard is the structured payload for the permanent "What is recorded / never recorded"
// card displayed in P17 Settings › Privacy and diagnostics and P24 Usage ledger (Master Plan 16.3,
// Dev Plan §14.1, WP-185 step 6).
type WhatIsRecordedCard struct {
	NoticeVersion             int32        `json:"notice_version"`
	AckedVersion              int32        `json:"acked_version"`
	AckedAt                   *int64       `json:"acked_at,omitempty"`
	ActiveTimeEnabled         bool         `json:"active_time_enabled"`
	PromptRetentionDays       int          `json:"prompt_retention_days"`
	CrashReportsAdminEnabled  bool         `json:"crash_reports_admin_enabled"`
	CrashReportsMemberEnabled bool         `json:"crash_reports_member_enabled"`
	CrashReportsEffective     bool         `json:"crash_reports_effective"`
	DiagnosticsRetentionDays  int          `json:"diagnostics_retention_days"`
	ContactAdmin              ContactAdmin `json:"contact_admin"`
	TitleKey                  string       `json:"title_key"`
	TitleEN                   string       `json:"title_en"`
	TitleZH                   string       `json:"title_zh"`
	Recorded                  []CardItem   `json:"recorded"`
	NeverRecorded             []CardItem   `json:"never_recorded"`
	NeverSummaryKey           string       `json:"never_summary_key"`
	NeverSummaryEN            string       `json:"never_summary_en"`
	NeverSummaryZH            string       `json:"never_summary_zh"`
	ReadNoticeKey             string       `json:"read_notice_key"`
	ReadNoticeEN              string       `json:"read_notice_en"`
	ReadNoticeZH              string       `json:"read_notice_zh"`
	ShowQ17PendingBanner      bool         `json:"show_q17_pending_banner"` // always false in v6 (Q17 answered)
}
