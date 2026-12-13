package automation

import (
	"encoding/json"
	"fmt"
	"strings"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
)

// Lifecycle states persisted in SQLite `automation.state`.
//
// Alignment with handover (WP-183, Master Plan C7) and automation.proto:
//   - Draft -> Testing -> Active (Published) -> Paused
//   - AwaitingApproval sits between Testing and Active when L1/L2 publishing requires dept_lead approval.
//   - SQLite stores "active" for Published so handover/service.go pauses active automations on
//     owner deactivation (`LOWER(state) IN ('active', 'enabled')`) and discovers all non-disabled rows.
const (
	StateDraft            = "draft"
	StateTesting          = "testing"
	StateAwaitingApproval = "awaiting_approval"
	StateActive           = "active" // Published
	StatePublished        = StateActive
	StatePaused           = "paused"
	StateDisabled         = "disabled"
	StateDeleted          = "deleted"
)

// Trigger kinds supported in automation definitions.
const (
	TriggerSchedule    = "schedule"
	TriggerWebhook     = "webhook"
	TriggerFeishuEvent = "feishu_event"
	TriggerGitEvent    = "git_event"
	TriggerPREvent     = "pr_event"
	TriggerManual      = "manual"
)

// Step kinds supported in automation definitions.
const (
	StepKindHermes       = "hermes"
	StepKindBuild        = "build"
	StepKindSideEffect   = "side_effect"
	StepKindMeetingNotes = "meeting_notes"
)

// Automation run states persisted in SQLite `run.state`.
const (
	RunStateRunning          = "running"
	RunStateCompleted        = "completed"
	RunStateFailed           = "failed"
	RunStatePaused           = "paused"
	RunStateStopped          = "stopped"
	RunStateAwaitingApproval = "awaiting_approval"
)

// LabelUnlimited is the canonical English label for a null budget cap (R50, Q6).
const LabelUnlimited = "Unlimited"

// StateToProto maps a DB/domain automation state to guildhall.v1.AutomationState.
func StateToProto(state string) v1.AutomationState {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case StateDraft, StateTesting:
		return v1.AutomationState_AUTOMATION_STATE_DRAFT
	case StateAwaitingApproval:
		return v1.AutomationState_AUTOMATION_STATE_AWAITING_APPROVAL
	case StateActive, "published", "enabled":
		return v1.AutomationState_AUTOMATION_STATE_ACTIVE
	case StatePaused, StateDisabled:
		return v1.AutomationState_AUTOMATION_STATE_PAUSED
	default:
		return v1.AutomationState_AUTOMATION_STATE_UNSPECIFIED
	}
}

// StatesFromProto expands a proto filter state into matching DB state strings.
func StatesFromProto(st v1.AutomationState) []string {
	switch st {
	case v1.AutomationState_AUTOMATION_STATE_DRAFT:
		return []string{StateDraft, StateTesting}
	case v1.AutomationState_AUTOMATION_STATE_AWAITING_APPROVAL:
		return []string{StateAwaitingApproval}
	case v1.AutomationState_AUTOMATION_STATE_ACTIVE:
		return []string{StateActive}
	case v1.AutomationState_AUTOMATION_STATE_PAUSED:
		return []string{StatePaused, StateDisabled}
	default:
		return nil
	}
}

// Definition is the structured schema parsed from `definition_json`.
type Definition struct {
	Description string            `json:"description,omitempty"`
	Triggers    []TriggerSpec     `json:"triggers"`
	Steps       []StepSpec        `json:"steps"`
	Tags        []string          `json:"tags,omitempty"`
	Variables   map[string]string `json:"variables,omitempty"`
}

// TriggerSpec defines one trigger that can launch an automation run.
type TriggerSpec struct {
	Kind string `json:"kind"` // schedule | webhook | feishu_event | git_event | pr_event | manual

	// Schedule trigger fields (either Cron 5-field expression or Cadence/IntervalSeconds).
	Cron            string `json:"cron,omitempty"`             // e.g. "0 9 * * 1-5" or "*/15 * * * *"
	Cadence         string `json:"cadence,omitempty"`          // daily | workdays | weekly | hourly | interval
	Hour            int    `json:"hour,omitempty"`             // 0..23
	Minute          int    `json:"minute,omitempty"`           // 0..59
	Weekday         string `json:"weekday,omitempty"`          // mon..sun
	IntervalSeconds int64  `json:"interval_seconds,omitempty"` // for cadence=interval
	Timezone        string `json:"timezone,omitempty"`         // IANA TZ or "hub_local"

	// Event / webhook / Git / PR trigger filters.
	EventType    string            `json:"event_type,omitempty"` // e.g. "feishu.minutes.ready", "pr.opened", "pr.merged", "push"
	RepositoryID string            `json:"repository_id,omitempty"`
	Branch       string            `json:"branch,omitempty"` // exact name or trailing "*" prefix match
	Filter       map[string]string `json:"filter,omitempty"`
}

// StepSpec defines one ordered execution step inside an automation.
type StepSpec struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"` // hermes | build | side_effect | meeting_notes

	// Hermes reasoning step fields.
	Profile   string   `json:"profile,omitempty"`    // "coordinator" (default) | "reporter" | "coder"
	Prompt    string   `json:"prompt,omitempty"`     // prompt template supporting {{var}} substitution
	Skills    []string `json:"skills,omitempty"`     // optional Hermes project skill names
	DataClass string   `json:"data_class,omitempty"` // public | internal | confidential | restricted

	// Build step fields (submitted strictly through buildq).
	BuildKind    string `json:"build_kind,omitempty"` // compile | test | ui-test | package | package-preview
	Cmd          string `json:"cmd,omitempty"`
	CwdRel       string `json:"cwd_rel,omitempty"`
	RepositoryID string `json:"repository_id,omitempty"`
	Branch       string `json:"branch,omitempty"`
	Toolchain    string `json:"toolchain,omitempty"`
	Priority     string `json:"priority,omitempty"` // normal | background | maintenance
	TimeoutS     int32  `json:"timeout_s,omitempty"`

	// Side-effect step fields (governed by autonomy L0/L1/L2 + red lines).
	EffectKind    string         `json:"effect_kind,omitempty"`   // e.g. "feishu.doc.append", "backlog.update", "webhook.post"
	EffectTarget  string         `json:"effect_target,omitempty"` // target resource identifier
	EffectPayload map[string]any `json:"effect_payload,omitempty"`
}

// DraftData holds an unpublished draft when editing an already-published or paused automation.
type DraftData struct {
	Name           string `json:"name"`
	Autonomy       string `json:"autonomy"`
	DefinitionJSON string `json:"definition_json"`
	BudgetCapMicro *int64 `json:"budget_cap_micro,omitempty"`
	Version        int64  `json:"version"`
	TestedVersion  int64  `json:"tested_version,omitempty"`
	UpdatedAt      int64  `json:"updated_at"`
}

// definitionEnvelope is persisted in SQLite `automation.definition` (TEXT column in 0001_init.sql)
// to hold rich automation metadata, nullable budget cap, schedule timestamps, test verification
// state, kill-switch pause tracking, and an optional unpublished draft with zero schema migrations.
type definitionEnvelope struct {
	EnvelopeVersion    int        `json:"_envelope_v"`
	Name               string     `json:"name"`
	DefinitionJSON     string     `json:"definition_json"`
	BudgetCapMicro     *int64     `json:"budget_cap_micro,omitempty"` // nil = Unlimited (R50, Q6)
	LastRunAt          *int64     `json:"last_run_at,omitempty"`
	NextRunAt          *int64     `json:"next_run_at,omitempty"`
	TestedVersion      int64      `json:"tested_version,omitempty"`
	ApprovalRefID      string     `json:"approval_ref_id,omitempty"`
	PausedByKillSwitch bool       `json:"paused_by_kill_switch,omitempty"`
	PausedReason       string     `json:"paused_reason,omitempty"`
	Draft              *DraftData `json:"draft,omitempty"`
	CreatedAt          int64      `json:"created_at,omitempty"`
	UpdatedAt          int64      `json:"updated_at,omitempty"`
}

func decodeDefinitionEnvelope(raw string) definitionEnvelope {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return definitionEnvelope{EnvelopeVersion: 1}
	}
	var probe struct {
		EnvelopeVersion int `json:"_envelope_v"`
	}
	if err := json.Unmarshal([]byte(trimmed), &probe); err == nil && probe.EnvelopeVersion > 0 {
		var env definitionEnvelope
		if err := json.Unmarshal([]byte(trimmed), &env); err == nil {
			// Enforce R50: never treat 0 as a cap; nil means Unlimited.
			if env.BudgetCapMicro != nil && *env.BudgetCapMicro <= 0 {
				env.BudgetCapMicro = nil
			}
			if env.Draft != nil && env.Draft.BudgetCapMicro != nil && *env.Draft.BudgetCapMicro <= 0 {
				env.Draft.BudgetCapMicro = nil
			}
			return env
		}
	}
	// Legacy or raw seed JSON in `automation.definition`: wrap transparently.
	return definitionEnvelope{
		EnvelopeVersion: 1,
		DefinitionJSON:  trimmed,
	}
}

func encodeDefinitionEnvelope(env definitionEnvelope) (string, error) {
	env.EnvelopeVersion = 1
	if env.BudgetCapMicro != nil && *env.BudgetCapMicro <= 0 {
		env.BudgetCapMicro = nil
	}
	if env.Draft != nil && env.Draft.BudgetCapMicro != nil && *env.Draft.BudgetCapMicro <= 0 {
		env.Draft.BudgetCapMicro = nil
	}
	b, err := json.Marshal(env)
	if err != nil {
		return "", fmt.Errorf("automation: encode definition envelope: %w", err)
	}
	return string(b), nil
}

// ParseDefinition parses and validates an automation `definition_json` payload.
func ParseDefinition(raw string) (Definition, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return Definition{}, newError(ErrInvalidArgument, "definition_json is required", nil)
	}
	var def Definition
	if err := json.Unmarshal([]byte(trimmed), &def); err != nil {
		return Definition{}, newError(ErrInvalidArgument, fmt.Sprintf("invalid definition_json: %v", err), err)
	}
	if len(def.Triggers) == 0 {
		return Definition{}, newError(ErrInvalidArgument, "definition must declare at least one trigger", nil)
	}
	for i, tr := range def.Triggers {
		if err := ValidateTriggerSpec(tr); err != nil {
			return Definition{}, newError(ErrInvalidArgument, fmt.Sprintf("trigger[%d]: %v", i, err), err)
		}
	}
	if len(def.Steps) == 0 {
		return Definition{}, newError(ErrInvalidArgument, "definition must declare at least one step", nil)
	}
	seenIDs := make(map[string]struct{}, len(def.Steps))
	for i := range def.Steps {
		st := &def.Steps[i]
		st.ID = strings.TrimSpace(st.ID)
		if st.ID == "" {
			st.ID = fmt.Sprintf("step_%d", i+1)
		}
		if _, dup := seenIDs[st.ID]; dup {
			return Definition{}, newError(ErrInvalidArgument, fmt.Sprintf("duplicate step id %q", st.ID), nil)
		}
		seenIDs[st.ID] = struct{}{}
		st.Kind = strings.ToLower(strings.TrimSpace(st.Kind))
		switch st.Kind {
		case StepKindHermes:
			if strings.TrimSpace(st.Prompt) == "" {
				return Definition{}, newError(ErrInvalidArgument, fmt.Sprintf("step %q (hermes) requires non-empty prompt", st.ID), nil)
			}
			if st.Profile == "" {
				st.Profile = "coordinator"
			}
			if st.DataClass != "" && !policy.ValidDataClass(policy.DataClass(st.DataClass)) {
				return Definition{}, newError(ErrInvalidArgument, fmt.Sprintf("step %q has invalid data_class %q", st.ID, st.DataClass), nil)
			}
		case StepKindBuild:
			if strings.TrimSpace(st.Cmd) == "" {
				return Definition{}, newError(ErrInvalidArgument, fmt.Sprintf("step %q (build) requires non-empty cmd", st.ID), nil)
			}
			if st.BuildKind == "" {
				st.BuildKind = "test"
			}
		case StepKindSideEffect:
			if strings.TrimSpace(st.EffectKind) == "" || strings.TrimSpace(st.EffectTarget) == "" {
				return Definition{}, newError(ErrInvalidArgument, fmt.Sprintf("step %q (side_effect) requires effect_kind and effect_target", st.ID), nil)
			}
		case StepKindMeetingNotes:
			if st.Profile == "" {
				st.Profile = "reporter"
			}
		default:
			return Definition{}, newError(ErrInvalidArgument, fmt.Sprintf("step %q has unsupported kind %q", st.ID, st.Kind), nil)
		}
	}
	return def, nil
}

// Automation is the domain representation of one automation row (`automation` table).
type Automation struct {
	ID                 string
	ProjectID          string
	OwnerID            string
	OwnerName          string
	Name               string
	Version            int64
	Autonomy           policy.AutonomyLevel
	DefinitionJSON     string
	Definition         Definition
	State              string // draft | testing | awaiting_approval | active | paused | disabled
	LastRunAt          *int64
	NextRunAt          *int64
	BudgetCapMicro     *int64 // nil = Unlimited (R50, Q6)
	TestedVersion      int64
	ApprovalRefID      string
	PausedByKillSwitch bool
	PausedReason       string
	Draft              *Automation // unpublished draft when State is active/paused
	CreatedAt          int64
	UpdatedAt          int64
}

// BudgetLabel returns "Unlimited" when BudgetCapMicro is nil, else the formatted micro value.
func (a *Automation) BudgetLabel() string {
	if a == nil || a.BudgetCapMicro == nil {
		return LabelUnlimited
	}
	return fmt.Sprintf("%d", *a.BudgetCapMicro)
}

// ToProto converts Automation to *guildhallv1.Automation.
func (a *Automation) ToProto() *v1.Automation {
	if a == nil {
		return nil
	}
	out := &v1.Automation{
		Id:             a.ID,
		ProjectId:      a.ProjectID,
		Owner:          &v1.MemberRef{MemberId: a.OwnerID, Name: a.OwnerName},
		Name:           a.Name,
		Version:        a.Version,
		Autonomy:       string(a.Autonomy),
		DefinitionJson: a.DefinitionJSON,
		State:          StateToProto(a.State),
	}
	if a.LastRunAt != nil {
		out.LastRunAt = proto.Int64(*a.LastRunAt)
	}
	if a.NextRunAt != nil {
		out.NextRunAt = proto.Int64(*a.NextRunAt)
	}
	// R50 / Q6: nil = Unlimited (omit optional proto field).
	if a.BudgetCapMicro != nil && *a.BudgetCapMicro > 0 {
		out.BudgetCapMicro = proto.Int64(*a.BudgetCapMicro)
	}
	return out
}

// StepResult captures the outcome of one executed step within an automation run.
type StepResult struct {
	StepID        string `json:"step_id"`
	StepName      string `json:"step_name"`
	Kind          string `json:"kind"`
	State         string `json:"state"` // completed | failed | draft_only | awaiting_approval | paused | skipped
	Output        string `json:"output,omitempty"`
	BuildJobID    string `json:"build_job_id,omitempty"`
	ApprovalRefID string `json:"approval_ref_id,omitempty"`
	ProposalBatch string `json:"proposal_batch_id,omitempty"`
	TokensIn      int64  `json:"tokens_in,omitempty"`
	TokensOut     int64  `json:"tokens_out,omitempty"`
	CostMicro     int64  `json:"cost_micro,omitempty"`
	Error         string `json:"error,omitempty"`
}

// AutomationRun captures one execution of an automation (persisted in table `run`).
type AutomationRun struct {
	ID             string       `json:"id"`
	AutomationID   string       `json:"automation_id"`
	ProjectID      string       `json:"project_id"`
	Version        int64        `json:"version"`
	InitiatorID    string       `json:"initiator_id"`
	TriggerKind    string       `json:"trigger_kind"`
	State          string       `json:"state"`
	StartedAt      int64        `json:"started_at"`
	EndedAt        *int64       `json:"ended_at,omitempty"`
	Test           bool         `json:"test"`
	Summary        string       `json:"summary"`
	RunID          string       `json:"run_id"`
	Steps          []StepResult `json:"steps,omitempty"`
	BudgetWarnings []string     `json:"budget_warnings,omitempty"`
	TotalTokensIn  int64        `json:"total_tokens_in,omitempty"`
	TotalTokensOut int64        `json:"total_tokens_out,omitempty"`
	TotalCostMicro int64        `json:"total_cost_micro,omitempty"`
}

// ToProto converts AutomationRun to *guildhallv1.AutomationRun.
func (r AutomationRun) ToProto() *v1.AutomationRun {
	out := &v1.AutomationRun{
		Id:           r.ID,
		AutomationId: r.AutomationID,
		Version:      r.Version,
		State:        r.State,
		StartedAt:    r.StartedAt,
		Test:         r.Test,
		Summary:      r.Summary,
		RunId:        r.RunID,
	}
	if r.EndedAt != nil {
		out.EndedAt = proto.Int64(*r.EndedAt)
	}
	return out
}

type runSummaryEnvelope struct {
	EnvelopeVersion int          `json:"_run_v"`
	ProjectID       string       `json:"project_id,omitempty"`
	Version         int64        `json:"version"`
	Test            bool         `json:"test"`
	TriggerKind     string       `json:"trigger_kind,omitempty"`
	Summary         string       `json:"summary"`
	Steps           []StepResult `json:"steps,omitempty"`
	BudgetWarnings  []string     `json:"budget_warnings,omitempty"`
	TotalTokensIn   int64        `json:"total_tokens_in,omitempty"`
	TotalTokensOut  int64        `json:"total_tokens_out,omitempty"`
	TotalCostMicro  int64        `json:"total_cost_micro,omitempty"`
}

func encodeRunSummary(env runSummaryEnvelope) string {
	env.EnvelopeVersion = 1
	b, err := json.Marshal(env)
	if err != nil {
		return env.Summary
	}
	return string(b)
}

func decodeRunSummary(raw string) runSummaryEnvelope {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return runSummaryEnvelope{}
	}
	var env runSummaryEnvelope
	if err := json.Unmarshal([]byte(trimmed), &env); err == nil && env.EnvelopeVersion > 0 {
		return env
	}
	return runSummaryEnvelope{Summary: trimmed}
}

// AutomationTemplate is a built-in automation template returned by ListTemplates.
type AutomationTemplate struct {
	ID             string
	NameKey        string
	DescriptionKey string
	DefinitionJSON string
}

// ToProto converts AutomationTemplate to *guildhallv1.AutomationTemplate.
func (t AutomationTemplate) ToProto() *v1.AutomationTemplate {
	return &v1.AutomationTemplate{
		Id:             t.ID,
		NameKey:        t.NameKey,
		DescriptionKey: t.DescriptionKey,
		DefinitionJson: t.DefinitionJSON,
	}
}

// TriggerEvent represents an external webhook, Feishu event, or Git/PR event routed to automations.
type TriggerEvent struct {
	Kind         string            // webhook | feishu_event | git_event | pr_event
	EventType    string            // e.g. "feishu.minutes.ready", "pr.opened", "pr.merged", "push"
	ProjectID    string            // target project
	RepositoryID string            // optional (for git/pr events)
	Branch       string            // optional (for git/pr events)
	Attributes   map[string]string // arbitrary metadata for filter matching and {{var}} template rendering
	PayloadText  string            // optional event text (never from a private thread)
	SourceRef    string            // external event / minutes / PR reference ID
}

// OwnedAutomation describes an automation owned by a member (for V6 handover discovery).
type OwnedAutomation struct {
	ID        string
	ProjectID string
	Name      string
	OwnerID   string
	Autonomy  policy.AutonomyLevel
	State     string
	Version   int64
}

// ---------- P8 Meeting Notes Proposals ----------

const (
	ProposalKindBacklogItem = "backlog_item"
	ProposalKindActionItem  = "action_item"
	ProposalKindThread      = "thread"
	ProposalKindDecision    = "decision"

	ProposalStatePending  = "pending"
	ProposalStateApplied  = "applied"
	ProposalStateRejected = "rejected"

	MeetingBatchStatePendingReview    = "pending_review"
	MeetingBatchStatePartiallyApplied = "partially_applied"
	MeetingBatchStateApplied          = "applied"
	MeetingBatchStateDismissed        = "dismissed"
)

// MeetingProposal is one proposed backlog item, action item, thread, or decision extracted from
// meeting notes (P8). Proposals ALWAYS start in state `pending` and require human confirmation.
type MeetingProposal struct {
	ID             string `json:"id"`
	ApprovalRefID  string `json:"approval_ref_id"`
	Kind           string `json:"kind"` // backlog_item | action_item | thread | decision
	Title          string `json:"title"`
	Description    string `json:"description"`
	SuggestedOwner string `json:"suggested_owner,omitempty"`
	Priority       string `json:"priority,omitempty"`
	State          string `json:"state"` // pending | applied | rejected
	AppliedRef     string `json:"applied_ref,omitempty"`
	ReviewedBy     string `json:"reviewed_by,omitempty"`
	ReviewedAt     *int64 `json:"reviewed_at,omitempty"`
	ReviewNote     string `json:"review_note,omitempty"`
}

// MeetingNotesBatch holds a set of P8 proposals generated from one meeting-notes document.
type MeetingNotesBatch struct {
	ID          string            `json:"id"`
	ProjectID   string            `json:"project_id"`
	Title       string            `json:"title"`
	SourceRef   string            `json:"source_ref,omitempty"`
	TriggeredBy string            `json:"triggered_by"`
	State       string            `json:"state"`
	Proposals   []MeetingProposal `json:"proposals"`
	CreatedAt   int64             `json:"created_at"`
	UpdatedAt   int64             `json:"updated_at"`
}

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
