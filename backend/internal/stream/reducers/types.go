package reducers

import (
	"maps"
	"slices"
	"strings"

	guildhallv1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

// TopicKind identifies the stream topic family handled by a reducer.
type TopicKind string

const (
	TopicThread  TopicKind = "thread"
	TopicProject TopicKind = "project"
	TopicMe      TopicKind = "me"
	TopicBuildq  TopicKind = "buildq"
	TopicJob     TopicKind = "job"
	TopicHub     TopicKind = "hub"
	TopicTeam    TopicKind = "team"
	TopicWall    TopicKind = "wall"
	TopicSigning TopicKind = "signing"
)

// AllTopicKinds lists every supported topic kind in canonical order.
var AllTopicKinds = []TopicKind{
	TopicThread,
	TopicProject,
	TopicMe,
	TopicBuildq,
	TopicJob,
	TopicHub,
	TopicTeam,
	TopicWall,
	TopicSigning,
}

// TopicKindOf extracts the TopicKind from a concrete stream topic string.
func TopicKindOf(topic string) (TopicKind, bool) {
	switch {
	case strings.HasPrefix(topic, "thread:") && len(topic) > len("thread:"):
		return TopicThread, true
	case strings.HasPrefix(topic, "project:") && len(topic) > len("project:"):
		return TopicProject, true
	case topic == "me":
		return TopicMe, true
	case topic == "buildq":
		return TopicBuildq, true
	case strings.HasPrefix(topic, "job:") && len(topic) > len("job:"):
		return TopicJob, true
	case topic == "hub":
		return TopicHub, true
	case topic == "team":
		return TopicTeam, true
	case topic == "wall":
		return TopicWall, true
	case topic == "signing":
		return TopicSigning, true
	default:
		return "", false
	}
}

// Outcome describes the deterministic protocol outcome of reducing a single ServerFrame.
type Outcome string

const (
	OutcomeNone           Outcome = ""
	OutcomeSnapshot       Outcome = "snapshot"
	OutcomeApplied        Outcome = "applied"
	OutcomeDuplicate      Outcome = "duplicate"
	OutcomeGap            Outcome = "gap"
	OutcomeResync         Outcome = "resync"
	OutcomeAwaitingResync Outcome = "awaiting_resync"
	OutcomeUnknownEvent   Outcome = "unknown_event"
	OutcomeEphemeral      Outcome = "ephemeral"
	OutcomeHubStatus      Outcome = "hub_status"
	OutcomeIgnored        Outcome = "ignored"
	OutcomeIgnoredTopic   Outcome = "ignored_topic"
)

// BaseState carries the common stream protocol state shared by every topic reducer.
type BaseState struct {
	Topic         string  `json:"topic"`
	LastSeq       int64   `json:"last_seq"`
	HasSnapshot   bool    `json:"has_snapshot"`
	NeedsResync   bool    `json:"needs_resync"`
	ResyncReason  string  `json:"resync_reason"`
	ResyncFromSeq int64   `json:"resync_from_seq"`
	LastOutcome   Outcome `json:"last_outcome"`
}

// MemberRefState is the canonical projection of guildhall.v1.MemberRef.
type MemberRefState struct {
	MemberID string `json:"member_id"`
	Name     string `json:"name"`
}

// BlobRefState is the canonical projection of guildhall.v1.BlobRef.
type BlobRefState struct {
	SHA256      string `json:"sha256"`
	SizeBytes   int64  `json:"size_bytes"`
	ContentType string `json:"content_type"`
	Name        string `json:"name"`
}

// AttachmentState is the canonical projection of guildhall.v1.Attachment.
type AttachmentState struct {
	Blob          *BlobRefState `json:"blob"`
	PreviewSHA256 string        `json:"preview_sha256"`
}

// ReactionState is the canonical projection of guildhall.v1.Reaction.
type ReactionState struct {
	Emoji     string   `json:"emoji"`
	MemberIDs []string `json:"member_ids"`
}

// MessageRecord is the canonical projection of guildhall.v1.Message.
type MessageRecord struct {
	ID          string            `json:"id"`
	ThreadID    string            `json:"thread_id"`
	Seq         int64             `json:"seq"`
	SenderID    string            `json:"sender_id"`
	ClientMsgID string            `json:"client_msg_id"`
	Kind        string            `json:"kind"`
	Mode        string            `json:"mode"`
	State       string            `json:"state"`
	Text        string            `json:"text"`
	Attachments []AttachmentState `json:"attachments"`
	TurnID      string            `json:"turn_id"`
	CreatedAt   int64             `json:"created_at"`
	Reactions   []ReactionState   `json:"reactions"`
	ReplyToID   string            `json:"reply_to_id"`
}

// ThreadRecord is the canonical projection of guildhall.v1.Thread.
type ThreadRecord struct {
	ID              string `json:"id"`
	ProjectID       string `json:"project_id"`
	Visibility      string `json:"visibility"`
	CreatorID       string `json:"creator_id"`
	Title           string `json:"title"`
	Status          string `json:"status"`
	BackendOverride string `json:"backend_override"`
	RepositoryID    string `json:"repository_id"`
	Branch          string `json:"branch"`
	ParentThreadID  string `json:"parent_thread_id"`
	ParentSeq       int64  `json:"parent_seq"`
	BudgetCapMicro  *int64 `json:"budget_cap_micro"`
	LastSeq         int64  `json:"last_seq"`
	CreatedAt       int64  `json:"created_at"`
	UpdatedAt       int64  `json:"updated_at"`
	QueuedMessages  int32  `json:"queued_messages"`
	WaitingReason   string `json:"waiting_reason"`
	Unread          int64  `json:"unread"`
}

// TurnRecord is the canonical projection of guildhall.v1.Turn.
type TurnRecord struct {
	ID                string   `json:"id"`
	ThreadID          string   `json:"thread_id"`
	InitiatorID       string   `json:"initiator_id"`
	CosenderIDs       []string `json:"cosender_ids"`
	State             string   `json:"state"`
	Backend           string   `json:"backend"`
	Profile           string   `json:"profile"`
	Model             string   `json:"model"`
	Effort            string   `json:"effort"`
	StartedAt         *int64   `json:"started_at"`
	EndedAt           *int64   `json:"ended_at"`
	TokensIn          int64    `json:"tokens_in"`
	TokensOut         int64    `json:"tokens_out"`
	CostMicro         int64    `json:"cost_micro"`
	EndReason         string   `json:"end_reason"`
	MergedMessageSeqs []int64  `json:"merged_message_seqs"`
}

// TurnWaitingDetailState is the canonical projection of guildhall.v1.TurnWaitingDetail.
type TurnWaitingDetailState struct {
	WindowEndAt       *int64 `json:"window_end_at"`
	WindowStartAt     *int64 `json:"window_start_at"`
	EtaAt             *int64 `json:"eta_at"`
	ExpectedDurationS *int64 `json:"expected_duration_s"`
	NAhead            *int32 `json:"n_ahead"`
	StartedByName     string `json:"started_by_name"`
	ActionKey         string `json:"action_key"`
	LockResource      string `json:"lock_resource"`
	JobID             string `json:"job_id"`
}

// TurnWaitingState is the canonical projection of guildhall.v1.TurnWaiting.
type TurnWaitingState struct {
	TurnID string                  `json:"turn_id"`
	Reason string                  `json:"reason"`
	Detail *TurnWaitingDetailState `json:"detail"`
}

// StreamingTextState holds an in-progress agent text or reasoning summary buffer.
type StreamingTextState struct {
	TurnID string `json:"turn_id"`
	ItemID string `json:"item_id"`
	Kind   string `json:"kind"`
	Text   string `json:"text"`
}

// PlanStepState is the canonical projection of guildhall.v1.PlanStep.
type PlanStepState struct {
	Title string `json:"title"`
	State string `json:"state"`
}

// AgentToolState is the canonical projection of guildhall.v1.AgentTool plus terminal output bytes.
type AgentToolState struct {
	TurnID               string `json:"turn_id"`
	CallID               string `json:"call_id"`
	Tool                 string `json:"tool"`
	Title                string `json:"title"`
	InputSummary         string `json:"input_summary"`
	OutputSummary        string `json:"output_summary"`
	State                string `json:"state"`
	ExitCode             *int32 `json:"exit_code"`
	TerminalOutputBase64 string `json:"terminal_output_base64"`
}

// AgentFileChangeState is the canonical projection of guildhall.v1.AgentFileChanged.
type AgentFileChangeState struct {
	TurnID    string `json:"turn_id"`
	Path      string `json:"path"`
	Change    string `json:"change"`
	Additions int32  `json:"additions"`
	Deletions int32  `json:"deletions"`
}

// AgentQuestionState is the canonical projection of guildhall.v1.AgentQuestion.
type AgentQuestionState struct {
	TurnID   string   `json:"turn_id"`
	Question string   `json:"question"`
	Options  []string `json:"options"`
}

// ApprovalState is the canonical projection of guildhall.v1.ApprovalPayload.
type ApprovalState struct {
	ApprovalID     string `json:"approval_id"`
	Category       string `json:"category"`
	State          string `json:"state"`
	FeishuInstance string `json:"feishu_instance"`
	Deadline       *int64 `json:"deadline"`
	Summary        string `json:"summary"`
}

// LockState tracks an active or waited branch lock on a thread.
type LockState struct {
	Resource      string `json:"resource"`
	State         string `json:"state"`
	HolderTurnID  string `json:"holder_turn_id"`
	FencingToken  int64  `json:"fencing_token"`
	WaitingTurnID string `json:"waiting_turn_id"`
}

// SideEffectRecord is the canonical projection of guildhall.v1.SideEffect.
type SideEffectRecord struct {
	ID          string `json:"id"`
	OriginKind  string `json:"origin_kind"`
	OriginID    string `json:"origin_id"`
	ThreadID    string `json:"thread_id"`
	InitiatorID string `json:"initiator_id"`
	Kind        string `json:"kind"`
	Target      string `json:"target"`
	State       string `json:"state"`
	Attempts    int32  `json:"attempts"`
	Result      string `json:"result"`
	CreatedAt   int64  `json:"created_at"`
	UpdatedAt   int64  `json:"updated_at"`
	ResolvedBy  string `json:"resolved_by"`
	Resolution  string `json:"resolution"`
}

// CatchUpCardState is the canonical projection of guildhall.v1.CatchUpCard.
type CatchUpCardState struct {
	ThreadID     string `json:"thread_id"`
	Text         string `json:"text"`
	UpdatedAt    int64  `json:"updated_at"`
	UpdatedBy    string `json:"updated_by"`
	Version      int64  `json:"version"`
	CoversUpToEq int64  `json:"covers_up_to_seq"`
}

// DecisionRecord is the canonical projection of guildhall.v1.Decision.
type DecisionRecord struct {
	ID        string `json:"id"`
	ThreadID  string `json:"thread_id"`
	MessageID string `json:"message_id"`
	What      string `json:"what"`
	Why       string `json:"why"`
	Who       string `json:"who"`
	At        int64  `json:"at"`
}

// InterruptedState is the canonical projection of guildhall.v1.ThreadInterrupted.
type InterruptedState struct {
	Confirmed []string `json:"confirmed"`
	Uncertain []string `json:"uncertain"`
}

// MemberPresenceState is the canonical projection of guildhall.v1.MemberPresence.
type MemberPresenceState struct {
	MemberID string `json:"member_id"`
	State    string `json:"state"`
}

// RouteState is the canonical projection of guildhall.v1.Route.
type RouteState struct {
	Kind            string `json:"kind"`
	NodeID          string `json:"node_id"`
	NodeName        string `json:"node_name"`
	CloudRunnerID   string `json:"cloud_runner_id"`
	CloudRunnerName string `json:"cloud_runner_name"`
	Label           string `json:"label"`
	ReasonKey       string `json:"reason_key"`
}

// SignedWithState is the canonical projection of guildhall.v1.SignedWith.
type SignedWithState struct {
	AppKey        string `json:"app_key"`
	Method        string `json:"method"`
	DevinfoCommit string `json:"devinfo_commit"`
	Label         string `json:"label"`
}

// ManualWindowState is the canonical projection of guildhall.v1.ManualWindow.
type ManualWindowState struct {
	By     string `json:"by"`
	ByName string `json:"by_name"`
	At     int64  `json:"at"`
}

// ArtifactState is the canonical projection of guildhall.v1.Artifact.
type ArtifactState struct {
	Name           string `json:"name"`
	SHA256         string `json:"sha256"`
	SizeBytes      int64  `json:"size_bytes"`
	RetentionClass string `json:"retention_class"`
}

// BuildJobRecord is the canonical projection of guildhall.v1.BuildJob plus live progress fields.
type BuildJobRecord struct {
	ID              string             `json:"id"`
	Kind            string             `json:"kind"`
	ProjectID       string             `json:"project_id"`
	ThreadID        string             `json:"thread_id"`
	TurnID          string             `json:"turn_id"`
	InitiatorID     string             `json:"initiator_id"`
	Priority        string             `json:"priority"`
	State           string             `json:"state"`
	EnqueuedAt      int64              `json:"enqueued_at"`
	StartedAt       *int64             `json:"started_at"`
	EndedAt         *int64             `json:"ended_at"`
	Cmd             string             `json:"cmd"`
	CwdRel          string             `json:"cwd_rel"`
	SrcCommit       string             `json:"src_commit"`
	TimeoutS        int32              `json:"timeout_s"`
	ExitCode        *int32             `json:"exit_code"`
	Summary         string             `json:"summary"`
	Artifacts       []ArtifactState    `json:"artifacts"`
	ReplacedBy      string             `json:"replaced_by"`
	ResourceClass   string             `json:"resource_class"`
	Route           *RouteState        `json:"route"`
	NodeID          string             `json:"node_id"`
	NodeName        string             `json:"node_name"`
	RanOn           string             `json:"ran_on"`
	WaitingReason   string             `json:"waiting_reason"`
	NeedsSigning    bool               `json:"needs_signing"`
	SignedWith      *SignedWithState   `json:"signed_with"`
	BuildNumber     *int64             `json:"build_number"`
	RetryOf         string             `json:"retry_of"`
	EndReason       string             `json:"end_reason"`
	Position        int32              `json:"position"`
	EtaAt           *int64             `json:"eta_at"`
	NodeRequired    bool               `json:"node_required"`
	ManualWindow    *ManualWindowState `json:"manual_window"`
	HeavyType       string             `json:"heavy_type"`
	Requires        []string           `json:"requires"`
	Title           string             `json:"title"`
	AppKey          string             `json:"app_key"`
	Channel         string             `json:"channel"`
	ProgressPercent *int32             `json:"progress_percent"`
	ProgressLabel   string             `json:"progress_label"`
}

// QueueStatusState is the canonical projection of guildhall.v1.QueueStatus.
type QueueStatusState struct {
	Paused       bool               `json:"paused"`
	PausedBy     string             `json:"paused_by"`
	PausedAt     *int64             `json:"paused_at"`
	Length       int32              `json:"length"`
	RunningJobID string             `json:"running_job_id"`
	ManualWindow *ManualWindowState `json:"manual_window"`
}

// SignOffRequestRecord is the canonical projection of guildhall.v1.SignOffRequest.
type SignOffRequestRecord struct {
	RequestID       string           `json:"request_id"`
	JobID           string           `json:"job_id"`
	ThreadID        string           `json:"thread_id"`
	AppKey          string           `json:"app_key"`
	Version         string           `json:"version"`
	BuildNumber     int64            `json:"build_number"`
	Kind            string           `json:"kind"`
	RequiredSigners int32            `json:"required_signers"`
	Signers         []MemberRefState `json:"signers"`
	State           string           `json:"state"`
	ExpiresAt       int64            `json:"expires_at"`
}

// ProjectRecord is the canonical projection of guildhall.v1.Project.
type ProjectRecord struct {
	ID             string   `json:"id"`
	OrganizationID string   `json:"organization_id"`
	Name           string   `json:"name"`
	Stage          string   `json:"stage"`
	DefaultBackend string   `json:"default_backend"`
	FeishuGroupID  string   `json:"feishu_group_id"`
	FeishuBaseApp  string   `json:"feishu_base_app"`
	RepositoryIDs  []string `json:"repository_ids"`
	CreatedAt      int64    `json:"created_at"`
	Version        int64    `json:"version"`
	DepartmentID   string   `json:"department_id"`
}

// BoardCardState is the canonical projection of guildhall.v1.BoardCard.
type BoardCardState struct {
	BacklogItemID string `json:"backlog_item_id"`
	Column        string `json:"column"`
	SortKey       string `json:"sort_key"`
	Version       int64  `json:"version"`
}

// SyncConflictState is the canonical projection of guildhall.v1.SyncConflict.
type SyncConflictState struct {
	Field      string `json:"field"`
	LocalJSON  string `json:"local_json"`
	RemoteJSON string `json:"remote_json"`
	BaseJSON   string `json:"base_json"`
}

// BacklogItemRecord is the canonical projection of guildhall.v1.BacklogItem.
type BacklogItemRecord struct {
	ID             string              `json:"id"`
	ProjectID      string              `json:"project_id"`
	Key            string              `json:"key"`
	Title          string              `json:"title"`
	FieldsJSON     string              `json:"fields_json"`
	Version        int64               `json:"version"`
	FeishuRecordID string              `json:"feishu_record_id"`
	SyncState      string              `json:"sync_state"`
	Conflicts      []SyncConflictState `json:"conflicts"`
	UpdatedBy      string              `json:"updated_by"`
	UpdatedAt      int64               `json:"updated_at"`
	Card           *BoardCardState     `json:"card"`
}

// DailyLogEntryRecord is the canonical projection of guildhall.v1.DailyLogEntry.
type DailyLogEntryRecord struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`
	Day       string `json:"day"`
	Kind      string `json:"kind"`
	Ref       string `json:"ref"`
	Body      string `json:"body"`
	At        int64  `json:"at"`
}

// RoleGrantRecord is the canonical projection of guildhall.v1.RoleGrant.
type RoleGrantRecord struct {
	MemberID  string `json:"member_id"`
	Role      string `json:"role"`
	Scope     string `json:"scope"`
	GrantedBy string `json:"granted_by"`
	GrantedAt int64  `json:"granted_at"`
	ExpiresAt *int64 `json:"expires_at"`
	Reason    string `json:"reason"`
	GrantID   string `json:"grant_id"`
}

// MemberRecord is the canonical projection of guildhall.v1.Member.
type MemberRecord struct {
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	Status         string            `json:"status"`
	FeishuOpenID   string            `json:"feishu_open_id"`
	FeishuUnionID  string            `json:"feishu_union_id"`
	Language       string            `json:"language"`
	GitName        string            `json:"git_name"`
	GitEmail       string            `json:"git_email"`
	GithubLogin    string            `json:"github_login"`
	DepartmentID   string            `json:"department_id"`
	DepartmentName string            `json:"department_name"`
	ProvisionedBy  string            `json:"provisioned_by"`
	ProvisionedAt  *int64            `json:"provisioned_at"`
	DeactivatedAt  *int64            `json:"deactivated_at"`
	DeactivatedBy  string            `json:"deactivated_by"`
	LastSignInAt   *int64            `json:"last_sign_in_at"`
	Roles          []RoleGrantRecord `json:"roles"`
	ProjectIDs     []string          `json:"project_ids"`
	IsOwner        bool              `json:"is_owner"`
	Version        int64             `json:"version"`
	FocusUntil     *int64            `json:"focus_until"`
}

// NotificationRecord is the canonical projection of guildhall.v1.Notification.
type NotificationRecord struct {
	ID        string            `json:"id"`
	Kind      string            `json:"kind"`
	Ref       string            `json:"ref"`
	State     string            `json:"state"`
	HeldUntil *int64            `json:"held_until"`
	At        int64             `json:"at"`
	TitleKey  string            `json:"title_key"`
	Params    map[string]string `json:"params"`
	Link      string            `json:"link"`
}

// SettingRecord is the canonical projection of guildhall.v1.Setting.
type SettingRecord struct {
	Key         string `json:"key"`
	Scope       string `json:"scope"`
	ValueJSON   string `json:"value_json"`
	DefaultJSON string `json:"default_json"`
	IsSet       bool   `json:"is_set"`
	Version     int64  `json:"version"`
	UpdatedBy   string `json:"updated_by"`
	UpdatedAt   *int64 `json:"updated_at"`
	EditRole    string `json:"edit_role"`
}

// PrivacyRecord is the canonical projection of guildhall.v1.PrivacyState plus derived needs_ack.
type PrivacyRecord struct {
	CurrentVersion int32 `json:"current_version"`
	AckedVersion   int32 `json:"acked_version"`
	NeedsAck       bool  `json:"needs_ack"`
}

// OwnershipTransferRecord is the canonical projection of guildhall.v1.OwnershipTransfer.
type OwnershipTransferRecord struct {
	ID         string          `json:"id"`
	From       *MemberRefState `json:"from"`
	To         *MemberRefState `json:"to"`
	StartedAt  int64           `json:"started_at"`
	ExpiresAt  int64           `json:"expires_at"`
	State      string          `json:"state"`
	ResolvedAt *int64          `json:"resolved_at"`
}

// AlertRoutedRecord is the canonical projection of guildhall.v1.AlertRouted.
type AlertRoutedRecord struct {
	AlertID         string `json:"alert_id"`
	EscalationLevel int32  `json:"escalation_level"`
}

// HubProfileState is the canonical projection of guildhall.v1.HubProfile.
type HubProfileState struct {
	Name          string `json:"name"`
	MemoryBytes   int64  `json:"memory_bytes"`
	DiskClass     string `json:"disk_class"`
	Forced        bool   `json:"forced"`
	RestartNeeded bool   `json:"restart_needed"`
	DisplayName   string `json:"display_name"`
	DisplayKey    string `json:"display_key"`
	Detected      string `json:"detected"`
}

// DegradedReasonState is the canonical projection of guildhall.v1.DegradedReason.
type DegradedReasonState struct {
	Kind              string            `json:"kind"`
	Since             int64             `json:"since"`
	ExpectedUntil     *int64            `json:"expected_until"`
	ExpectedDurationS *int64            `json:"expected_duration_s"`
	Params            map[string]string `json:"params"`
}

// MemoryStatusState is the canonical projection of guildhall.v1.MemoryStatus.
type MemoryStatusState struct {
	Pressure             string `json:"pressure"`
	UsedBytes            int64  `json:"used_bytes"`
	TotalBytes           int64  `json:"total_bytes"`
	SwapBytes            int64  `json:"swap_bytes"`
	CompressedBytes      int64  `json:"compressed_bytes"`
	SwapWritesTodayBytes int64  `json:"swap_writes_today_bytes"`
}

// DiskStatusState is the canonical projection of guildhall.v1.DiskStatus.
type DiskStatusState struct {
	UsedPercent int32 `json:"used_percent"`
	Level       int32 `json:"level"`
	FreeBytes   int64 `json:"free_bytes"`
}

// HubQueueStatusState is the canonical projection of guildhall.v1.HubQueueStatus.
type HubQueueStatusState struct {
	Paused       bool   `json:"paused"`
	PausedBy     string `json:"paused_by"`
	PausedAt     *int64 `json:"paused_at"`
	Length       int32  `json:"length"`
	RunningJobID string `json:"running_job_id"`
	RunningRoute string `json:"running_route"`
}

// WindowStatusState is the canonical projection of guildhall.v1.WindowStatus.
type WindowStatusState struct {
	Enabled          bool     `json:"enabled"`
	Effective        bool     `json:"effective"`
	Active           bool     `json:"active"`
	Manual           bool     `json:"manual"`
	ManualBy         string   `json:"manual_by"`
	ManualAt         *int64   `json:"manual_at"`
	Start            string   `json:"start"`
	End              string   `json:"end"`
	Days             []string `json:"days"`
	NextStartAt      *int64   `json:"next_start_at"`
	NextEndAt        *int64   `json:"next_end_at"`
	State            string   `json:"state"`
	HeavyJobsWaiting int32    `json:"heavy_jobs_waiting"`
	ConfigVersion    int64    `json:"config_version"`
}

// UpsStatusState is the canonical projection of guildhall.v1.UpsStatus.
type UpsStatusState struct {
	Present     bool   `json:"present"`
	OnBattery   bool   `json:"on_battery"`
	Percent     int32  `json:"percent"`
	MinutesLeft int32  `json:"minutes_left"`
	State       string `json:"state"`
}

// KillSwitchStatusState is the canonical projection of guildhall.v1.KillSwitchStatus.
type KillSwitchStatusState struct {
	On                 bool   `json:"on"`
	Scope              string `json:"scope"`
	IncludeBuildIntake bool   `json:"include_build_intake"`
}

// AlertCountsState is the canonical projection of guildhall.v1.AlertCounts.
type AlertCountsState struct {
	Open           int32 `json:"open"`
	Critical       int32 `json:"critical"`
	Warning        int32 `json:"warning"`
	Info           int32 `json:"info"`
	Unacknowledged int32 `json:"unacknowledged"`
}

// OnDutyPersonState is the canonical projection of guildhall.v1.OnDutyPerson.
type OnDutyPersonState struct {
	MemberID string `json:"member_id"`
	Name     string `json:"name"`
	Until    int64  `json:"until"`
}

// OnDutyNowState is the canonical projection of guildhall.v1.OnDutyNow.
type OnDutyNowState struct {
	Primary          *OnDutyPersonState `json:"primary"`
	Backup           *OnDutyPersonState `json:"backup"`
	RosterConfigured bool               `json:"roster_configured"`
}

// HubStatusState is the canonical projection of guildhall.v1.HubStatus.
type HubStatusState struct {
	SentAt     int64                  `json:"sent_at"`
	Degraded   []DegradedReasonState  `json:"degraded"`
	AffectsMe  []string               `json:"affects_me"`
	Memory     *MemoryStatusState     `json:"memory"`
	Disk       *DiskStatusState       `json:"disk"`
	Queue      *HubQueueStatusState   `json:"queue"`
	Profile    *HubProfileState       `json:"profile"`
	Window     *WindowStatusState     `json:"window"`
	Ups        *UpsStatusState        `json:"ups"`
	KillSwitch *KillSwitchStatusState `json:"kill_switch"`
	Recovering bool                   `json:"recovering"`
	Alerts     *AlertCountsState      `json:"alerts"`
	OnDuty     *OnDutyNowState        `json:"on_duty"`
}

// HeaderIndicatorState is the canonical global header indicator projection derived from HubStatus
// per Dev Plan §2.7 and Master Plan C2.
type HeaderIndicatorState struct {
	Visible     bool     `json:"visible"`
	PrimaryKind string   `json:"primary_kind"`
	ExtraCount  int32    `json:"extra_count"`
	AffectsMe   []string `json:"affects_me"`
}

// AlertRecord is the canonical projection of guildhall.v1.Alert.
type AlertRecord struct {
	ID              string            `json:"id"`
	Kind            string            `json:"kind"`
	Severity        string            `json:"severity"`
	State           string            `json:"state"`
	Source          string            `json:"source"`
	SubjectRef      string            `json:"subject_ref"`
	TitleKey        string            `json:"title_key"`
	Params          map[string]string `json:"params"`
	CreatedAt       int64             `json:"created_at"`
	LastSeenAt      int64             `json:"last_seen_at"`
	Count           int32             `json:"count"`
	RoutedTo        *MemberRefState   `json:"routed_to"`
	EscalationLevel int32             `json:"escalation_level"`
	AssignedTo      *MemberRefState   `json:"assigned_to"`
	AckedBy         *MemberRefState   `json:"acked_by"`
	AckedAt         *int64            `json:"acked_at"`
	ResolvedBy      *MemberRefState   `json:"resolved_by"`
	ResolvedAt      *int64            `json:"resolved_at"`
	Note            string            `json:"note"`
	DedupeKey       string            `json:"dedupe_key"`
}

// NodeResourcesState is the canonical projection of guildhall.v1.NodeResources.
type NodeResourcesState struct {
	CPUCores       int32   `json:"cpu_cores"`
	MemBytes       int64   `json:"mem_bytes"`
	DiskFreeBytes  int64   `json:"disk_free_bytes"`
	DiskTotalBytes int64   `json:"disk_total_bytes"`
	Load1          float64 `json:"load1"`
	NodeTimeMs     int64   `json:"node_time_ms"`
}

// NodeCheckState is the canonical projection of guildhall.v1.NodeCheck.
type NodeCheckState struct {
	Key       string            `json:"key"`
	State     string            `json:"state"`
	DetailKey string            `json:"detail_key"`
	Args      map[string]string `json:"args"`
	At        int64             `json:"at"`
}

// BuildNodeRecord is the canonical projection of guildhall.v1.BuildNode.
type BuildNodeRecord struct {
	ID             string              `json:"id"`
	Name           string              `json:"name"`
	OS             string              `json:"os"`
	Arch           string              `json:"arch"`
	Owner          *MemberRefState     `json:"owner"`
	State          string              `json:"state"`
	Capabilities   []string            `json:"capabilities"`
	Labels         []string            `json:"labels"`
	PinnedKinds    []string            `json:"pinned_kinds"`
	TrustedSigning bool                `json:"trusted_signing"`
	Overflow       bool                `json:"overflow"`
	Enabled        bool                `json:"enabled"`
	Resources      *NodeResourcesState `json:"resources"`
	LastSeenAt     *int64              `json:"last_seen_at"`
	Version        string              `json:"version"`
	CertNotAfter   *int64              `json:"cert_not_after"`
	RunningJobID   string              `json:"running_job_id"`
	Checks         []NodeCheckState    `json:"checks"`
	SetupStep      *int32              `json:"setup_step"`
	ClockSkewMs    *int64              `json:"clock_skew_ms"`
	Health         []string            `json:"health"`
	RegisteredBy   string              `json:"registered_by"`
	CreatedAt      int64               `json:"created_at"`
	VersionRow     int64               `json:"version_row"`
}

// TwoPersonRequestRecord is the canonical projection of guildhall.v1.TwoPersonRequest.
type TwoPersonRequestRecord struct {
	ID              string          `json:"id"`
	Action          string          `json:"action"`
	Target          string          `json:"target"`
	Summary         string          `json:"summary"`
	Initiator       *MemberRefState `json:"initiator"`
	InitiatedAt     int64           `json:"initiated_at"`
	ExpiresAt       int64           `json:"expires_at"`
	NeedsSuperAdmin bool            `json:"needs_super_admin"`
	State           string          `json:"state"`
	Second          *MemberRefState `json:"second"`
	SecondAt        *int64          `json:"second_at"`
	SoloDueAt       *int64          `json:"solo_due_at"`
	Result          string          `json:"result"`
}

// HubGuardState is the canonical projection of guildhall.v1.HubGuard.
type HubGuardState struct {
	Guard  string `json:"guard"`
	Level  string `json:"level"`
	Detail string `json:"detail"`
}

// MissedJobRefState is the canonical projection of guildhall.v1.MissedJobRef.
type MissedJobRefState struct {
	Job    string `json:"job"`
	DueAt  int64  `json:"due_at"`
	Reason string `json:"reason"`
}

// HandoverItemRecord is the canonical projection of guildhall.v1.HandoverItem.
type HandoverItemRecord struct {
	ID          string          `json:"id"`
	HandoverID  string          `json:"handover_id"`
	Kind        string          `json:"kind"`
	Ref         string          `json:"ref"`
	Summary     string          `json:"summary"`
	SuggestedTo *MemberRefState `json:"suggested_to"`
	State       string          `json:"state"`
	ResolvedTo  *MemberRefState `json:"resolved_to"`
	ResolvedBy  string          `json:"resolved_by"`
	ResolvedAt  *int64          `json:"resolved_at"`
	Note        string          `json:"note"`
}

// HandoverRecord tracks a handover checklist updated by handover.* events on hub.
type HandoverRecord struct {
	HandoverID string               `json:"handover_id"`
	MemberID   string               `json:"member_id"`
	OpenItems  int32                `json:"open_items"`
	Completed  bool                 `json:"completed"`
	Items      []HandoverItemRecord `json:"items"`
}

// ExclusiveWindowSettingState is the canonical projection of guildhall.v1.ExclusiveWindowSetting.
type ExclusiveWindowSettingState struct {
	Enabled bool     `json:"enabled"`
	Start   string   `json:"start"`
	End     string   `json:"end"`
	Days    []string `json:"days"`
	TZ      string   `json:"tz"`
}

// WindowChangedRecord is the canonical projection of guildhall.v1.WindowChanged.
type WindowChangedRecord struct {
	Setting      *ExclusiveWindowSettingState `json:"setting"`
	Version      int64                        `json:"version"`
	By           string                       `json:"by"`
	DerivedTimes map[string]string            `json:"derived_times"`
}

// TestCheckState is the canonical projection of guildhall.v1.TestCheck.
type TestCheckState struct {
	Key        string            `json:"key"`
	State      string            `json:"state"`
	ErrorText  string            `json:"error_text"`
	DurationMs int64             `json:"duration_ms"`
	Facts      map[string]string `json:"facts"`
}

// TestResultState is the canonical projection of guildhall.v1.TestResult.
type TestResultState struct {
	TestID    string           `json:"test_id"`
	State     string           `json:"state"`
	Checks    []TestCheckState `json:"checks"`
	StartedAt int64            `json:"started_at"`
	EndedAt   *int64           `json:"ended_at"`
	Summary   string           `json:"summary"`
}

// TestRecord tracks an async test updated by test.progress/test.completed/signing.windows_test/devinfo.remote_tested.
type TestRecord struct {
	TestID    string           `json:"test_id"`
	Kind      string           `json:"kind"`
	SubjectID string           `json:"subject_id"`
	Result    *TestResultState `json:"result"`
}

// BackupTargetRecord is the canonical projection of guildhall.v1.BackupTarget (never carries secrets).
type BackupTargetRecord struct {
	ID              string           `json:"id"`
	Name            string           `json:"name"`
	Kind            string           `json:"kind"`
	SecretSet       bool             `json:"secret_set"`
	ExtraRecipients []string         `json:"extra_recipients"`
	Enabled         bool             `json:"enabled"`
	LastTest        *TestResultState `json:"last_test"`
	LastBackupAt    *int64           `json:"last_backup_at"`
	LastRestoreTest *TestResultState `json:"last_restore_test"`
	Version         int64            `json:"version"`
}

// StorageStatusRecord is the canonical projection of guildhall.v1.StorageStatus.
type StorageStatusRecord struct {
	ArchiveStatus string               `json:"archive_status"`
	LastPushAt    *int64               `json:"last_push_at"`
	LagSeconds    *int64               `json:"lag_seconds"`
	Targets       []BackupTargetRecord `json:"targets"`
}

// CloudRunnerRecord is the canonical projection of guildhall.v1.CloudRunner.
type CloudRunnerRecord struct {
	ID                string           `json:"id"`
	Name              string           `json:"name"`
	Provider          string           `json:"provider"`
	Repository        string           `json:"repository"`
	Labels            []string         `json:"labels"`
	SecretSet         bool             `json:"secret_set"`
	CostPerMinuteNote string           `json:"cost_per_minute_note"`
	SpendCapMicro     *int64           `json:"spend_cap_micro"`
	SpendMonthMicro   int64            `json:"spend_month_micro"`
	Enabled           bool             `json:"enabled"`
	LastTest          *TestResultState `json:"last_test"`
	Version           int64            `json:"version"`
}

// SettingChangedRecord is the canonical projection of guildhall.v1.SettingChanged.
type SettingChangedRecord struct {
	Key     string `json:"key"`
	Scope   string `json:"scope"`
	OldJSON string `json:"old_json"`
	NewJSON string `json:"new_json"`
	Version int64  `json:"version"`
	By      string `json:"by"`
}

// PrivacyAckRecord is the canonical projection of guildhall.v1.PrivacyAcked.
type PrivacyAckRecord struct {
	MemberID string `json:"member_id"`
	Version  int32  `json:"version"`
	Client   string `json:"client"`
	DeviceID string `json:"device_id"`
}

// WindowsSigningConfigState is the canonical projection of guildhall.v1.WindowsSigningConfig.
type WindowsSigningConfigState struct {
	PfxDevinfoPath    string `json:"pfx_devinfo_path"`
	Thumbprint        string `json:"thumbprint"`
	TimestampURL      string `json:"timestamp_url"`
	ExternalEndpoint  string `json:"external_endpoint"`
	ExternalSecretRef string `json:"external_secret_ref"`
}

// WindowsSigningProviderRecord is the canonical projection of guildhall.v1.WindowsSigningProvider.
type WindowsSigningProviderRecord struct {
	Provider         string                     `json:"provider"`
	LabelKey         string                     `json:"label_key"`
	PublisherSubject string                     `json:"publisher_subject"`
	CertExpiresAt    *int64                     `json:"cert_expires_at"`
	LastTest         *TestResultState           `json:"last_test"`
	Config           *WindowsSigningConfigState `json:"config"`
	Version          int64                      `json:"version"`
}

// DeveloperAccountRecord is the canonical projection of guildhall.v1.DeveloperAccount.
type DeveloperAccountRecord struct {
	ID          string           `json:"id"`
	Platform    string           `json:"platform"`
	AccountKey  string           `json:"account_key"`
	Status      string           `json:"status"`
	LastCheck   *TestResultState `json:"last_check"`
	ConfirmedBy *MemberRefState  `json:"confirmed_by"`
	ConfirmedAt *int64           `json:"confirmed_at"`
	Version     int64            `json:"version"`
}

// TeamMirrorState is the canonical projection of guildhall.v1.TeamMirror.
type TeamMirrorState struct {
	Enabled bool   `json:"enabled"`
	Org     string `json:"org"`
	Team    string `json:"team"`
}

// DevinfoRemoteRecord is the canonical projection of guildhall.v1.DevinfoRemote.
type DevinfoRemoteRecord struct {
	URL                string           `json:"url"`
	AuthKind           string           `json:"auth_kind"`
	SecretSet          bool             `json:"secret_set"`
	SSHPublicKey       string           `json:"ssh_public_key"`
	HostKeyFingerprint string           `json:"host_key_fingerprint"`
	TeamMirror         *TeamMirrorState `json:"team_mirror"`
	DriftLines         []string         `json:"drift_lines"`
	DriftReportedAt    *int64           `json:"drift_reported_at"`
	LastTest           *TestResultState `json:"last_test"`
	Version            int64            `json:"version"`
}

// ChecklistLinkState is the canonical projection of guildhall.v1.ChecklistLink.
type ChecklistLinkState struct {
	TitleKey string `json:"title_key"`
	URL      string `json:"url"`
}

// ChecklistStepRecord is the canonical projection of guildhall.v1.ChecklistStep.
type ChecklistStepRecord struct {
	RunID          string               `json:"run_id"`
	Index          int32                `json:"index"`
	Key            string               `json:"key"`
	Status         string               `json:"status"`
	DescriptionKey string               `json:"description_key"`
	Links          []ChecklistLinkState `json:"links"`
	Command        string               `json:"command"`
	Detail         string               `json:"detail"`
	AutoDetected   bool                 `json:"auto_detected"`
	Required       bool                 `json:"required"`
	UpdatedAt      *int64               `json:"updated_at"`
}

// ChecklistRunRecord is the canonical projection of guildhall.v1.ChecklistRun.
type ChecklistRunRecord struct {
	ID        string                `json:"id"`
	Kind      string                `json:"kind"`
	Subject   string                `json:"subject"`
	StartedBy *MemberRefState       `json:"started_by"`
	StartedAt int64                 `json:"started_at"`
	Status    string                `json:"status"`
	EndedAt   *int64                `json:"ended_at"`
	Steps     []ChecklistStepRecord `json:"steps"`
}

// DevinfoPinRecord is the canonical projection of guildhall.v1.DevinfoPin.
type DevinfoPinRecord struct {
	CommitSHA   string          `json:"commit_sha"`
	PinnedBy    *MemberRefState `json:"pinned_by"`
	PinnedAt    int64           `json:"pinned_at"`
	VerifyJobID string          `json:"verify_job_id"`
}

// CredentialExpiryRecord is the canonical projection of guildhall.v1.CredentialExpiry.
type CredentialExpiryRecord struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Path      string `json:"path"`
	AppKey    string `json:"app_key"`
	Platform  string `json:"platform"`
	ExpiresAt *int64 `json:"expires_at"`
	Level     string `json:"level"`
}

// SigningEventRecord is the canonical projection of guildhall.v1.SigningEvent.
type SigningEventRecord struct {
	ID        string          `json:"id"`
	JobID     string          `json:"job_id"`
	Initiator *MemberRefState `json:"initiator"`
	CommitSHA string          `json:"commit_sha"`
	Files     []string        `json:"files"`
	Purpose   string          `json:"purpose"`
	Result    string          `json:"result"`
	At        int64           `json:"at"`
}

// WallLineState is the canonical projection of guildhall.v1.WallLine.
type WallLineState struct {
	SenderName string `json:"sender_name"`
	Text       string `json:"text"`
	At         int64  `json:"at"`
	IsAgent    bool   `json:"is_agent"`
}

// WallThreadState is the canonical projection of guildhall.v1.WallThread.
type WallThreadState struct {
	ThreadID          string          `json:"thread_id"`
	ProjectID         string          `json:"project_id"`
	Title             string          `json:"title"`
	Status            string          `json:"status"`
	ActiveMemberNames []string        `json:"active_member_names"`
	Recent            []WallLineState `json:"recent"`
	UpdatedAt         int64           `json:"updated_at"`
}

// WallQueueState is the canonical projection of guildhall.v1.WallQueue.
type WallQueueState struct {
	Length            int32    `json:"length"`
	RunningJobID      string   `json:"running_job_id"`
	RunningTitle      string   `json:"running_title"`
	RunningRouteLabel string   `json:"running_route_label"`
	LogTail           []string `json:"log_tail"`
	HeavyWindowStart  string   `json:"heavy_window_start"`
	HeavyWindowEnd    string   `json:"heavy_window_end"`
	HeavyWindowActive bool     `json:"heavy_window_active"`
	RunNowByName      string   `json:"run_now_by_name"`
	RunNowAt          *int64   `json:"run_now_at"`
}

// WallProjectState is the canonical projection of guildhall.v1.WallProject.
type WallProjectState struct {
	ProjectID    string `json:"project_id"`
	Name         string `json:"name"`
	Stage        string `json:"stage"`
	OpenThreads  int32  `json:"open_threads"`
	RunningTurns int32  `json:"running_turns"`
}

// ---------- Conversion and cloning helpers ----------

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneInt32Ptr(p *int32) *int32 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneStrings(s []string) []string {
	if len(s) == 0 {
		return []string{}
	}
	return slices.Clone(s)
}

func cloneInt64s(s []int64) []int64 {
	if len(s) == 0 {
		return []int64{}
	}
	return slices.Clone(s)
}

func cloneStringMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	maps.Copy(out, m)
	return out
}

func cloneBoolMap(m map[string]bool) map[string]bool {
	out := make(map[string]bool, len(m))
	maps.Copy(out, m)
	return out
}

func memberRefFromProto(m *guildhallv1.MemberRef) *MemberRefState {
	if m == nil {
		return nil
	}
	return &MemberRefState{
		MemberID: m.GetMemberId(),
		Name:     m.GetName(),
	}
}

func cloneMemberRef(m *MemberRefState) *MemberRefState {
	if m == nil {
		return nil
	}
	cp := *m
	return &cp
}

func blobRefFromProto(b *guildhallv1.BlobRef) *BlobRefState {
	if b == nil {
		return nil
	}
	return &BlobRefState{
		SHA256:      b.GetSha256(),
		SizeBytes:   b.GetSizeBytes(),
		ContentType: b.GetContentType(),
		Name:        b.GetName(),
	}
}

func cloneBlobRef(b *BlobRefState) *BlobRefState {
	if b == nil {
		return nil
	}
	cp := *b
	return &cp
}

func attachmentsFromProto(list []*guildhallv1.Attachment) []AttachmentState {
	out := make([]AttachmentState, 0, len(list))
	for _, a := range list {
		out = append(out, AttachmentState{
			Blob:          blobRefFromProto(a.GetBlob()),
			PreviewSHA256: a.GetPreviewSha256(),
		})
	}
	return out
}

func cloneAttachments(list []AttachmentState) []AttachmentState {
	out := make([]AttachmentState, 0, len(list))
	for _, a := range list {
		out = append(out, AttachmentState{
			Blob:          cloneBlobRef(a.Blob),
			PreviewSHA256: a.PreviewSHA256,
		})
	}
	return out
}

func reactionsFromProto(list []*guildhallv1.Reaction) []ReactionState {
	out := make([]ReactionState, 0, len(list))
	for _, r := range list {
		out = append(out, ReactionState{
			Emoji:     r.GetEmoji(),
			MemberIDs: cloneStrings(r.GetMemberIds()),
		})
	}
	return out
}

func cloneReactions(list []ReactionState) []ReactionState {
	out := make([]ReactionState, 0, len(list))
	for _, r := range list {
		out = append(out, ReactionState{
			Emoji:     r.Emoji,
			MemberIDs: cloneStrings(r.MemberIDs),
		})
	}
	return out
}

func messageFromProto(m *guildhallv1.Message) MessageRecord {
	if m == nil {
		return MessageRecord{
			Attachments: []AttachmentState{},
			Reactions:   []ReactionState{},
		}
	}
	return MessageRecord{
		ID:          m.GetId(),
		ThreadID:    m.GetThreadId(),
		Seq:         m.GetSeq(),
		SenderID:    m.GetSenderId(),
		ClientMsgID: m.GetClientMsgId(),
		Kind:        m.GetKind().String(),
		Mode:        m.GetMode().String(),
		State:       m.GetState().String(),
		Text:        m.GetText(),
		Attachments: attachmentsFromProto(m.GetAttachments()),
		TurnID:      m.GetTurnId(),
		CreatedAt:   m.GetCreatedAt(),
		Reactions:   reactionsFromProto(m.GetReactions()),
		ReplyToID:   m.GetReplyToId(),
	}
}

func cloneMessage(m MessageRecord) MessageRecord {
	m.Attachments = cloneAttachments(m.Attachments)
	m.Reactions = cloneReactions(m.Reactions)
	return m
}

func cloneMessages(list []MessageRecord) []MessageRecord {
	out := make([]MessageRecord, 0, len(list))
	for _, m := range list {
		out = append(out, cloneMessage(m))
	}
	return out
}

func threadFromProto(t *guildhallv1.Thread) *ThreadRecord {
	if t == nil {
		return nil
	}
	return &ThreadRecord{
		ID:              t.GetId(),
		ProjectID:       t.GetProjectId(),
		Visibility:      t.GetVisibility().String(),
		CreatorID:       t.GetCreatorId(),
		Title:           t.GetTitle(),
		Status:          t.GetStatus().String(),
		BackendOverride: t.GetBackendOverride(),
		RepositoryID:    t.GetRepositoryId(),
		Branch:          t.GetBranch(),
		ParentThreadID:  t.GetParentThreadId(),
		ParentSeq:       t.GetParentSeq(),
		BudgetCapMicro:  cloneInt64Ptr(t.BudgetCapMicro),
		LastSeq:         t.GetLastSeq(),
		CreatedAt:       t.GetCreatedAt(),
		UpdatedAt:       t.GetUpdatedAt(),
		QueuedMessages:  t.GetQueuedMessages(),
		WaitingReason:   t.GetWaitingReason(),
		Unread:          t.GetUnread(),
	}
}

func cloneThreadRecord(t *ThreadRecord) *ThreadRecord {
	if t == nil {
		return nil
	}
	cp := *t
	cp.BudgetCapMicro = cloneInt64Ptr(t.BudgetCapMicro)
	return &cp
}

func turnFromProto(t *guildhallv1.Turn) *TurnRecord {
	if t == nil {
		return nil
	}
	return &TurnRecord{
		ID:                t.GetId(),
		ThreadID:          t.GetThreadId(),
		InitiatorID:       t.GetInitiatorId(),
		CosenderIDs:       cloneStrings(t.GetCosenderIds()),
		State:             t.GetState().String(),
		Backend:           t.GetBackend(),
		Profile:           t.GetProfile(),
		Model:             t.GetModel(),
		Effort:            t.GetEffort(),
		StartedAt:         cloneInt64Ptr(t.StartedAt),
		EndedAt:           cloneInt64Ptr(t.EndedAt),
		TokensIn:          t.GetTokensIn(),
		TokensOut:         t.GetTokensOut(),
		CostMicro:         t.GetCostMicro(),
		EndReason:         t.GetEndReason(),
		MergedMessageSeqs: cloneInt64s(t.GetMergedMessageSeqs()),
	}
}

func cloneTurnRecord(t *TurnRecord) *TurnRecord {
	if t == nil {
		return nil
	}
	cp := *t
	cp.CosenderIDs = cloneStrings(t.CosenderIDs)
	cp.StartedAt = cloneInt64Ptr(t.StartedAt)
	cp.EndedAt = cloneInt64Ptr(t.EndedAt)
	cp.MergedMessageSeqs = cloneInt64s(t.MergedMessageSeqs)
	return &cp
}

func routeFromProto(r *guildhallv1.Route) *RouteState {
	if r == nil {
		return nil
	}
	return &RouteState{
		Kind:            r.GetKind().String(),
		NodeID:          r.GetNodeId(),
		NodeName:        r.GetNodeName(),
		CloudRunnerID:   r.GetCloudRunnerId(),
		CloudRunnerName: r.GetCloudRunnerName(),
		Label:           r.GetLabel(),
		ReasonKey:       r.GetReasonKey(),
	}
}

func cloneRoute(r *RouteState) *RouteState {
	if r == nil {
		return nil
	}
	cp := *r
	return &cp
}

func signedWithFromProto(s *guildhallv1.SignedWith) *SignedWithState {
	if s == nil {
		return nil
	}
	return &SignedWithState{
		AppKey:        s.GetAppKey(),
		Method:        s.GetMethod(),
		DevinfoCommit: s.GetDevinfoCommit(),
		Label:         s.GetLabel(),
	}
}

func cloneSignedWith(s *SignedWithState) *SignedWithState {
	if s == nil {
		return nil
	}
	cp := *s
	return &cp
}

func manualWindowFromProto(m *guildhallv1.ManualWindow) *ManualWindowState {
	if m == nil {
		return nil
	}
	return &ManualWindowState{
		By:     m.GetBy(),
		ByName: m.GetByName(),
		At:     m.GetAt(),
	}
}

func cloneManualWindow(m *ManualWindowState) *ManualWindowState {
	if m == nil {
		return nil
	}
	cp := *m
	return &cp
}

func artifactsFromProto(list []*guildhallv1.Artifact) []ArtifactState {
	out := make([]ArtifactState, 0, len(list))
	for _, a := range list {
		out = append(out, ArtifactState{
			Name:           a.GetName(),
			SHA256:         a.GetSha256(),
			SizeBytes:      a.GetSizeBytes(),
			RetentionClass: a.GetRetentionClass(),
		})
	}
	return out
}

func buildJobFromProto(j *guildhallv1.BuildJob) BuildJobRecord {
	if j == nil {
		return BuildJobRecord{
			Artifacts: []ArtifactState{},
			Requires:  []string{},
		}
	}
	return BuildJobRecord{
		ID:            j.GetId(),
		Kind:          j.GetKind().String(),
		ProjectID:     j.GetProjectId(),
		ThreadID:      j.GetThreadId(),
		TurnID:        j.GetTurnId(),
		InitiatorID:   j.GetInitiatorId(),
		Priority:      j.GetPriority().String(),
		State:         j.GetState().String(),
		EnqueuedAt:    j.GetEnqueuedAt(),
		StartedAt:     cloneInt64Ptr(j.StartedAt),
		EndedAt:       cloneInt64Ptr(j.EndedAt),
		Cmd:           j.GetCmd(),
		CwdRel:        j.GetCwdRel(),
		SrcCommit:     j.GetSrcCommit(),
		TimeoutS:      j.GetTimeoutS(),
		ExitCode:      cloneInt32Ptr(j.ExitCode),
		Summary:       j.GetSummary(),
		Artifacts:     artifactsFromProto(j.GetArtifacts()),
		ReplacedBy:    j.GetReplacedBy(),
		ResourceClass: j.GetResourceClass().String(),
		Route:         routeFromProto(j.GetRoute()),
		NodeID:        j.GetNodeId(),
		NodeName:      j.GetNodeName(),
		RanOn:         j.GetRanOn(),
		WaitingReason: j.GetWaitingReason(),
		NeedsSigning:  j.GetNeedsSigning(),
		SignedWith:    signedWithFromProto(j.GetSignedWith()),
		BuildNumber:   cloneInt64Ptr(j.BuildNumber),
		RetryOf:       j.GetRetryOf(),
		EndReason:     j.GetEndReason(),
		Position:      j.GetPosition(),
		EtaAt:         cloneInt64Ptr(j.EtaAt),
		NodeRequired:  j.GetNodeRequired(),
		ManualWindow:  manualWindowFromProto(j.GetManualWindow()),
		HeavyType:     j.GetHeavyType(),
		Requires:      cloneStrings(j.GetRequires()),
		Title:         j.GetTitle(),
		AppKey:        j.GetAppKey(),
		Channel:       j.GetChannel(),
	}
}

func cloneBuildJob(j BuildJobRecord) BuildJobRecord {
	j.StartedAt = cloneInt64Ptr(j.StartedAt)
	j.EndedAt = cloneInt64Ptr(j.EndedAt)
	j.ExitCode = cloneInt32Ptr(j.ExitCode)
	j.Artifacts = slices.Clone(j.Artifacts)
	if j.Artifacts == nil {
		j.Artifacts = []ArtifactState{}
	}
	j.Route = cloneRoute(j.Route)
	j.SignedWith = cloneSignedWith(j.SignedWith)
	j.BuildNumber = cloneInt64Ptr(j.BuildNumber)
	j.EtaAt = cloneInt64Ptr(j.EtaAt)
	j.ManualWindow = cloneManualWindow(j.ManualWindow)
	j.Requires = cloneStrings(j.Requires)
	j.ProgressPercent = cloneInt32Ptr(j.ProgressPercent)
	return j
}

func cloneBuildJobs(list []BuildJobRecord) []BuildJobRecord {
	out := make([]BuildJobRecord, 0, len(list))
	for _, j := range list {
		out = append(out, cloneBuildJob(j))
	}
	return out
}

func applyBuildJobPayload(existing *BuildJobRecord, p *guildhallv1.BuildJobPayload, kind string) BuildJobRecord {
	var rec BuildJobRecord
	if p.GetJob() != nil {
		rec = buildJobFromProto(p.GetJob())
		if existing != nil {
			// Preserve live progress unless overwritten by a new progress or terminal event.
			rec.ProgressPercent = cloneInt32Ptr(existing.ProgressPercent)
			rec.ProgressLabel = existing.ProgressLabel
		}
	} else if existing != nil {
		rec = cloneBuildJob(*existing)
	} else {
		rec = BuildJobRecord{
			Artifacts: []ArtifactState{},
			Requires:  []string{},
		}
	}
	if p.GetPosition() != 0 || kind == "build.job.position" {
		rec.Position = p.GetPosition()
	}
	if kind == "build.job.queued" || kind == "build.job.position" {
		// Explicit null when absent (< 3 samples, R48).
		rec.EtaAt = cloneInt64Ptr(p.EtaAt)
	} else if p.EtaAt != nil {
		rec.EtaAt = cloneInt64Ptr(p.EtaAt)
	}
	if p.GetRoute() != nil {
		rec.Route = routeFromProto(p.GetRoute())
	}
	if kind == "build.job.started" && (rec.State == "" || rec.State == guildhallv1.JobState_JOB_STATE_UNSPECIFIED.String()) {
		rec.State = guildhallv1.JobState_JOB_STATE_RUNNING.String()
	}
	if kind == "build.job.progress" {
		rec.ProgressPercent = cloneInt32Ptr(p.Percent)
		rec.ProgressLabel = p.GetLabel()
	}
	if kind == "build.job.ended" {
		if p.GetSummary() != "" {
			rec.Summary = p.GetSummary()
		}
		rec.ProgressPercent = nil
		rec.ProgressLabel = ""
	}
	return rec
}

func applyBuildJobRouted(j *BuildJobRecord, p *guildhallv1.BuildJobRouted) {
	if p.GetRoute() != nil {
		j.Route = routeFromProto(p.GetRoute())
		if p.GetRoute().GetNodeId() != "" {
			j.NodeID = p.GetRoute().GetNodeId()
		}
		if p.GetRoute().GetNodeName() != "" {
			j.NodeName = p.GetRoute().GetNodeName()
		}
	}
	if p.GetNode() != "" && j.NodeName == "" {
		j.NodeName = p.GetNode()
	}
	j.NodeRequired = p.GetNodeRequired()
}

func queueStatusFromProto(s *guildhallv1.QueueStatus) *QueueStatusState {
	if s == nil {
		return nil
	}
	return &QueueStatusState{
		Paused:       s.GetPaused(),
		PausedBy:     s.GetPausedBy(),
		PausedAt:     cloneInt64Ptr(s.PausedAt),
		Length:       s.GetLength(),
		RunningJobID: s.GetRunningJobId(),
		ManualWindow: manualWindowFromProto(s.GetManualWindow()),
	}
}

func cloneQueueStatus(s *QueueStatusState) *QueueStatusState {
	if s == nil {
		return nil
	}
	cp := *s
	cp.PausedAt = cloneInt64Ptr(s.PausedAt)
	cp.ManualWindow = cloneManualWindow(s.ManualWindow)
	return &cp
}

func signOffFromProto(s *guildhallv1.SignOffRequest) SignOffRequestRecord {
	if s == nil {
		return SignOffRequestRecord{Signers: []MemberRefState{}}
	}
	signers := make([]MemberRefState, 0, len(s.GetSigners()))
	for _, ref := range s.GetSigners() {
		signers = append(signers, MemberRefState{
			MemberID: ref.GetMemberId(),
			Name:     ref.GetName(),
		})
	}
	return SignOffRequestRecord{
		RequestID:       s.GetRequestId(),
		JobID:           s.GetJobId(),
		ThreadID:        s.GetThreadId(),
		AppKey:          s.GetAppKey(),
		Version:         s.GetVersion(),
		BuildNumber:     s.GetBuildNumber(),
		Kind:            s.GetKind(),
		RequiredSigners: s.GetRequiredSigners(),
		Signers:         signers,
		State:           s.GetState().String(),
		ExpiresAt:       s.GetExpiresAt(),
	}
}

func cloneSignOff(s SignOffRequestRecord) SignOffRequestRecord {
	s.Signers = slices.Clone(s.Signers)
	if s.Signers == nil {
		s.Signers = []MemberRefState{}
	}
	return s
}

func cloneSignOffs(list []SignOffRequestRecord) []SignOffRequestRecord {
	out := make([]SignOffRequestRecord, 0, len(list))
	for _, s := range list {
		out = append(out, cloneSignOff(s))
	}
	return out
}

func roleGrantFromProto(g *guildhallv1.RoleGrant) RoleGrantRecord {
	if g == nil {
		return RoleGrantRecord{}
	}
	return RoleGrantRecord{
		MemberID:  g.GetMemberId(),
		Role:      g.GetRole().String(),
		Scope:     g.GetScope(),
		GrantedBy: g.GetGrantedBy(),
		GrantedAt: g.GetGrantedAt(),
		ExpiresAt: cloneInt64Ptr(g.ExpiresAt),
		Reason:    g.GetReason(),
		GrantID:   g.GetGrantId(),
	}
}

func roleGrantKey(g RoleGrantRecord) string {
	if g.GrantID != "" {
		return g.GrantID
	}
	return g.MemberID + "|" + g.Role + "|" + g.Scope
}

func cloneRoleGrant(g RoleGrantRecord) RoleGrantRecord {
	g.ExpiresAt = cloneInt64Ptr(g.ExpiresAt)
	return g
}

func cloneRoleGrants(list []RoleGrantRecord) []RoleGrantRecord {
	out := make([]RoleGrantRecord, 0, len(list))
	for _, g := range list {
		out = append(out, cloneRoleGrant(g))
	}
	return out
}

func memberFromProto(m *guildhallv1.Member) *MemberRecord {
	if m == nil {
		return nil
	}
	roles := make([]RoleGrantRecord, 0, len(m.GetRoles()))
	for _, r := range m.GetRoles() {
		roles = append(roles, roleGrantFromProto(r))
	}
	return &MemberRecord{
		ID:             m.GetId(),
		Name:           m.GetName(),
		Status:         m.GetStatus().String(),
		FeishuOpenID:   m.GetFeishuOpenId(),
		FeishuUnionID:  m.GetFeishuUnionId(),
		Language:       m.GetLanguage(),
		GitName:        m.GetGitName(),
		GitEmail:       m.GetGitEmail(),
		GithubLogin:    m.GetGithubLogin(),
		DepartmentID:   m.GetDepartmentId(),
		DepartmentName: m.GetDepartmentName(),
		ProvisionedBy:  m.GetProvisionedBy(),
		ProvisionedAt:  cloneInt64Ptr(m.ProvisionedAt),
		DeactivatedAt:  cloneInt64Ptr(m.DeactivatedAt),
		DeactivatedBy:  m.GetDeactivatedBy(),
		LastSignInAt:   cloneInt64Ptr(m.LastSignInAt),
		Roles:          roles,
		ProjectIDs:     cloneStrings(m.GetProjectIds()),
		IsOwner:        m.GetIsOwner(),
		Version:        m.GetVersion(),
		FocusUntil:     cloneInt64Ptr(m.FocusUntil),
	}
}

func cloneMember(m *MemberRecord) *MemberRecord {
	if m == nil {
		return nil
	}
	cp := *m
	cp.ProvisionedAt = cloneInt64Ptr(m.ProvisionedAt)
	cp.DeactivatedAt = cloneInt64Ptr(m.DeactivatedAt)
	cp.LastSignInAt = cloneInt64Ptr(m.LastSignInAt)
	cp.Roles = cloneRoleGrants(m.Roles)
	cp.ProjectIDs = cloneStrings(m.ProjectIDs)
	cp.FocusUntil = cloneInt64Ptr(m.FocusUntil)
	return &cp
}

func ownershipTransferFromProto(t *guildhallv1.OwnershipTransfer) *OwnershipTransferRecord {
	if t == nil {
		return nil
	}
	return &OwnershipTransferRecord{
		ID:         t.GetId(),
		From:       memberRefFromProto(t.GetFrom()),
		To:         memberRefFromProto(t.GetTo()),
		StartedAt:  t.GetStartedAt(),
		ExpiresAt:  t.GetExpiresAt(),
		State:      t.GetState().String(),
		ResolvedAt: cloneInt64Ptr(t.ResolvedAt),
	}
}

func cloneOwnershipTransfer(t *OwnershipTransferRecord) *OwnershipTransferRecord {
	if t == nil {
		return nil
	}
	cp := *t
	cp.From = cloneMemberRef(t.From)
	cp.To = cloneMemberRef(t.To)
	cp.ResolvedAt = cloneInt64Ptr(t.ResolvedAt)
	return &cp
}

func testResultFromProto(tr *guildhallv1.TestResult) *TestResultState {
	if tr == nil {
		return nil
	}
	checks := make([]TestCheckState, 0, len(tr.GetChecks()))
	for _, c := range tr.GetChecks() {
		checks = append(checks, TestCheckState{
			Key:        c.GetKey(),
			State:      c.GetState().String(),
			ErrorText:  c.GetErrorText(),
			DurationMs: c.GetDurationMs(),
			Facts:      cloneStringMap(c.GetFacts()),
		})
	}
	return &TestResultState{
		TestID:    tr.GetTestId(),
		State:     tr.GetState().String(),
		Checks:    checks,
		StartedAt: tr.GetStartedAt(),
		EndedAt:   cloneInt64Ptr(tr.EndedAt),
		Summary:   tr.GetSummary(),
	}
}

func cloneTestResult(tr *TestResultState) *TestResultState {
	if tr == nil {
		return nil
	}
	cp := *tr
	cp.EndedAt = cloneInt64Ptr(tr.EndedAt)
	cp.Checks = make([]TestCheckState, 0, len(tr.Checks))
	for _, c := range tr.Checks {
		c.Facts = cloneStringMap(c.Facts)
		cp.Checks = append(cp.Checks, c)
	}
	return &cp
}
