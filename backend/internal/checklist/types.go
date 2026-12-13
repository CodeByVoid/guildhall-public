package checklist

import (
	"fmt"
	"strings"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// Kind identifies one of the three WP-194 guided checklists (0003_v6.sql, checklist.proto).
type Kind string

const (
	KindAddApp               Kind = "add_app"
	KindAddReleaseManager    Kind = "add_release_manager"
	KindRemoveReleaseManager Kind = "remove_release_manager"
)

// Valid reports whether k is a supported guided checklist kind.
func (k Kind) Valid() bool {
	return k == KindAddApp || k == KindAddReleaseManager || k == KindRemoveReleaseManager
}

// RunStatus mirrors checklist_run.status in migration 0003_v6.sql.
type RunStatus string

const (
	RunRunning   RunStatus = "running"
	RunDone      RunStatus = "done"
	RunFailed    RunStatus = "failed"
	RunCancelled RunStatus = "cancelled"
)

// StepStatus mirrors checklist_step.status in migration 0003_v6.sql (`todo` in DB; accepts `to_do` input).
type StepStatus string

const (
	StepTodo    StepStatus = "todo"
	StepRunning StepStatus = "running"
	StepDone    StepStatus = "done"
	StepFailed  StepStatus = "failed"
	StepSkipped StepStatus = "skipped"
)

// ParseStepStatus parses a step status string, normalizing "to_do" -> "todo".
func ParseStepStatus(raw string) (StepStatus, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "todo", "to_do":
		return StepTodo, true
	case "running":
		return StepRunning, true
	case "done":
		return StepDone, true
	case "failed":
		return StepFailed, true
	case "skipped":
		return StepSkipped, true
	default:
		return "", false
	}
}

// Canonical detector identifiers referenced in ops/checklists/*.yaml (WP-194).
const (
	DetectorManual                       = "manual"
	DetectorDeveloperAccountsConfirmed   = "developer_accounts_confirmed"
	DetectorDevinfoAppRegistryExists     = "devinfo_app_registry_exists"
	DetectorAppleBundleIDsListed         = "apple_bundle_ids_listed"
	DetectorMatchBranchProfilesPresent   = "match_branch_profiles_present"
	DetectorAndroidKeystorePresent       = "android_keystore_present"
	DetectorWindowsIdentityPresent       = "windows_identity_present"
	DetectorDevinfoPinContainsApp        = "devinfo_pin_contains_app"
	DetectorAppRepoGuildYAMLPresent      = "app_repo_guild_yaml_present"
	DetectorDevinfoVerifyAppRepoGreen    = "devinfo_verify_app_repo_green"
	DetectorFirstPackageJobSucceeded     = "first_package_job_succeeded"
	DetectorReleaseManagerGrantPresent   = "release_manager_grant_present"
	DetectorRecipientInRecipientsYAML    = "recipient_in_recipients_yaml"
	DetectorReencryptCommitPresent       = "reencrypt_commit_present"
	DetectorDevinfoVerifyGreen           = "devinfo_verify_green"
	DetectorGitHubTeamMembershipPresent  = "github_team_membership_present"
	DetectorReleaseManagerGrantRevoked   = "release_manager_grant_revoked"
	DetectorGitHubTeamMembershipRemoved  = "github_team_membership_removed"
	DetectorRecipientRemovedAndReencrypt = "recipient_removed_and_reencrypted"
	DetectorSecretsRotatedAfterRemoval   = "secrets_rotated_after_removal"
	DetectorAccountRolesTransferred      = "account_roles_transferred"
	DetectorHandoverItemResolved         = "handover_item_resolved"
)

// Canonical audit actions and hub stream events (Dev Plan §21.19, §21.22).
const (
	AuditChecklistStarted     = "checklist.started"
	AuditChecklistStepUpdated = "checklist.step_updated"
	AuditChecklistCompleted   = "checklist.completed"
	AuditChecklistCancelled   = "checklist.cancelled"

	EventChecklistStarted     = "checklist.started"
	EventChecklistStepUpdated = "checklist.step_updated"
	EventChecklistCompleted   = "checklist.completed"
	EventChecklistCancelled   = "checklist.cancelled"
)

// LinkDefinition is a clickable link defined on a checklist step in ops/checklists/*.yaml.
type LinkDefinition struct {
	TitleKey string `yaml:"title_key" json:"title_key"`
	URL      string `yaml:"url" json:"url"`
}

// StepDefinition models one step entry inside ops/checklists/<kind>.yaml.
type StepDefinition struct {
	Key          string           `yaml:"key" json:"key"`
	TitleEN      string           `yaml:"title_en" json:"title_en"`
	TitleZH      string           `yaml:"title_zh" json:"title_zh"`
	WhatItDoesEN string           `yaml:"what_it_does_en" json:"what_it_does_en"`
	WhatItDoesZH string           `yaml:"what_it_does_zh" json:"what_it_does_zh"`
	Actor        string           `yaml:"actor" json:"actor"`
	Required     bool             `yaml:"required" json:"required"`
	Skippable    bool             `yaml:"skippable" json:"skippable"`
	Detector     string           `yaml:"detector" json:"detector"`
	RunbookRef   string           `yaml:"runbook_ref,omitempty" json:"runbook_ref,omitempty"`
	Command      string           `yaml:"command,omitempty" json:"command,omitempty"`
	Links        []LinkDefinition `yaml:"links,omitempty" json:"links,omitempty"`
}

// AutoDetected reports whether this step has an automatic hub-side detector.
func (s StepDefinition) AutoDetected() bool {
	d := strings.ToLower(strings.TrimSpace(s.Detector))
	return d != "" && d != DetectorManual
}

// Definition models one complete YAML file in ops/checklists/<kind>.yaml.
type Definition struct {
	SchemaVersion int              `yaml:"schema_version" json:"schema_version"`
	Kind          Kind             `yaml:"kind" json:"kind"`
	TitleEN       string           `yaml:"title_en" json:"title_en"`
	TitleZH       string           `yaml:"title_zh" json:"title_zh"`
	Steps         []StepDefinition `yaml:"steps" json:"steps"`
}

// Step represents a persisted checklist_step hydrated with its YAML definition and rendered commands.
type Step struct {
	RunID          string           `json:"run_id"`
	Index          int32            `json:"index"`
	Key            string           `json:"key"`
	Status         StepStatus       `json:"status"`
	TitleEN        string           `json:"title_en,omitempty"`
	TitleZH        string           `json:"title_zh,omitempty"`
	WhatItDoesEN   string           `json:"what_it_does_en,omitempty"`
	WhatItDoesZH   string           `json:"what_it_does_zh,omitempty"`
	DescriptionKey string           `json:"description_key"`
	Actor          string           `json:"actor,omitempty"`
	Links          []LinkDefinition `json:"links,omitempty"`
	Command        string           `json:"command,omitempty"`
	Detail         string           `json:"detail,omitempty"`
	Detector       string           `json:"detector,omitempty"`
	AutoDetected   bool             `json:"auto_detected"`
	Required       bool             `json:"required"`
	Skippable      bool             `json:"skippable"`
	UpdatedAt      *int64           `json:"updated_at,omitempty"`
}

// Run represents a persisted checklist_run hydrated with ordered Steps and optional linkage metadata.
type Run struct {
	ID             string                     `json:"id"`
	Kind           Kind                       `json:"kind"`
	Subject        string                     `json:"subject"`
	StartedBy      string                     `json:"started_by"`
	StartedByName  string                     `json:"started_by_name,omitempty"`
	StartedAt      int64                      `json:"started_at"`
	Status         RunStatus                  `json:"status"`
	EndedAt        *int64                     `json:"ended_at,omitempty"`
	Steps          []Step                     `json:"steps"`
	TwoPerson      *identity.TwoPersonPending `json:"two_person,omitempty"`
	HandoverID     string                     `json:"handover_id,omitempty"`
	HandoverItemID string                     `json:"handover_item_id,omitempty"`
}

// StepByKey finds a step in r by its canonical key.
func (r *Run) StepByKey(key string) (Step, bool) {
	if r == nil {
		return Step{}, false
	}
	for _, st := range r.Steps {
		if st.Key == key {
			return st, true
		}
	}
	return Step{}, false
}

// RotationItem describes one secret from ROTATION.md / credentials.yaml that a departing
// release manager could read and that must be rotated during remove_release_manager (WP-194).
type RotationItem struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Path        string `json:"path,omitempty"`
	LastRotated string `json:"last_rotated,omitempty"`
	Rotated     bool   `json:"rotated"`
	Reason      string `json:"reason,omitempty"`
}

// StartInput specifies Service.StartChecklist.
type StartInput struct {
	ActorID        string
	ClientKind     identity.ClientKind
	IdempotencyKey string
	Kind           Kind
	Subject        string
	Placeholders   map[string]string // optional template overrides (never secrets)
}

// UpdateStepInput specifies Service.UpdateChecklistStep.
type UpdateStepInput struct {
	ActorID        string
	ClientKind     identity.ClientKind
	IdempotencyKey string
	RunID          string
	Index          int32
	StepKey        string // optional alternative to Index when invoked from Go
	Status         StepStatus
	Detail         string
}

// UpdateStepResult returns the updated Step and the resulting RunStatus.
type UpdateStepResult struct {
	Step      Step
	RunStatus RunStatus
}

// CancelInput specifies Service.CancelChecklist.
type CancelInput struct {
	ActorID    string
	ClientKind identity.ClientKind
	RunID      string
	Reason     string
}

// --- Protobuf conversions ---

func KindToProto(k Kind) v1.ChecklistKind {
	switch k {
	case KindAddApp:
		return v1.ChecklistKind_CHECKLIST_KIND_ADD_APP
	case KindAddReleaseManager:
		return v1.ChecklistKind_CHECKLIST_KIND_ADD_RELEASE_MANAGER
	case KindRemoveReleaseManager:
		return v1.ChecklistKind_CHECKLIST_KIND_REMOVE_RELEASE_MANAGER
	default:
		return v1.ChecklistKind_CHECKLIST_KIND_UNSPECIFIED
	}
}

func KindFromProto(k v1.ChecklistKind) (Kind, error) {
	switch k {
	case v1.ChecklistKind_CHECKLIST_KIND_ADD_APP:
		return KindAddApp, nil
	case v1.ChecklistKind_CHECKLIST_KIND_ADD_RELEASE_MANAGER:
		return KindAddReleaseManager, nil
	case v1.ChecklistKind_CHECKLIST_KIND_REMOVE_RELEASE_MANAGER:
		return KindRemoveReleaseManager, nil
	default:
		return "", newError(ErrInvalidArgument, fmt.Sprintf("unsupported checklist kind %v", k), nil)
	}
}

func RunStatusToProto(s RunStatus) v1.ChecklistRunStatus {
	switch s {
	case RunRunning:
		return v1.ChecklistRunStatus_CHECKLIST_RUN_STATUS_RUNNING
	case RunDone:
		return v1.ChecklistRunStatus_CHECKLIST_RUN_STATUS_DONE
	case RunFailed:
		return v1.ChecklistRunStatus_CHECKLIST_RUN_STATUS_FAILED
	case RunCancelled:
		return v1.ChecklistRunStatus_CHECKLIST_RUN_STATUS_CANCELLED
	default:
		return v1.ChecklistRunStatus_CHECKLIST_RUN_STATUS_UNSPECIFIED
	}
}

func StepStatusToProto(s StepStatus) v1.ChecklistStepStatus {
	switch s {
	case StepTodo:
		return v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_TODO
	case StepRunning:
		return v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_RUNNING
	case StepDone:
		return v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_DONE
	case StepFailed:
		return v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_FAILED
	case StepSkipped:
		return v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_SKIPPED
	default:
		return v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_UNSPECIFIED
	}
}

func StepStatusFromProto(s v1.ChecklistStepStatus) (StepStatus, error) {
	switch s {
	case v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_TODO:
		return StepTodo, nil
	case v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_RUNNING:
		return StepRunning, nil
	case v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_DONE:
		return StepDone, nil
	case v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_FAILED:
		return StepFailed, nil
	case v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_SKIPPED:
		return StepSkipped, nil
	default:
		return "", newError(ErrInvalidArgument, fmt.Sprintf("unsupported checklist step status %v", s), nil)
	}
}

// StepToProto converts a domain Step to *guildhallv1.ChecklistStep.
func StepToProto(st Step) *v1.ChecklistStep {
	links := make([]*v1.ChecklistLink, 0, len(st.Links))
	for _, l := range st.Links {
		links = append(links, &v1.ChecklistLink{
			TitleKey: l.TitleKey,
			Url:      l.URL,
		})
	}
	out := &v1.ChecklistStep{
		RunId:          st.RunID,
		Index:          st.Index,
		Key:            st.Key,
		Status:         StepStatusToProto(st.Status),
		DescriptionKey: st.DescriptionKey,
		Links:          links,
		Command:        st.Command,
		Detail:         st.Detail,
		AutoDetected:   st.AutoDetected,
		Required:       st.Required,
	}
	if st.UpdatedAt != nil {
		out.UpdatedAt = proto.Int64(*st.UpdatedAt)
	}
	return out
}

// RunToProto converts a domain Run to *guildhallv1.ChecklistRun.
func RunToProto(r *Run) *v1.ChecklistRun {
	if r == nil {
		return nil
	}
	steps := make([]*v1.ChecklistStep, 0, len(r.Steps))
	for _, st := range r.Steps {
		steps = append(steps, StepToProto(st))
	}
	out := &v1.ChecklistRun{
		Id:      r.ID,
		Kind:    KindToProto(r.Kind),
		Subject: r.Subject,
		StartedBy: &v1.MemberRef{
			MemberId: r.StartedBy,
			Name:     r.StartedByName,
		},
		StartedAt: r.StartedAt,
		Status:    RunStatusToProto(r.Status),
		Steps:     steps,
	}
	if r.EndedAt != nil {
		out.EndedAt = proto.Int64(*r.EndedAt)
	}
	return out
}

func isMobileOrH5Client(kind identity.ClientKind) bool {
	switch kind {
	case identity.ClientKindIOS, identity.ClientKindIPadOS, identity.ClientKindAndroid, identity.ClientKindH5:
		return true
	default:
		return false
	}
}
