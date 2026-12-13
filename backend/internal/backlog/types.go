package backlog

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

// SyncState is the persisted Feishu sync state stored in `backlog_item.sync_state`
// (Master Plan Part 7.7, contracts/proto/guildhall/v1/backlog.proto).
type SyncState string

const (
	SyncStateSynced    SyncState = "synced"
	SyncStatePending   SyncState = "pending"
	SyncStateConflict  SyncState = "conflict"
	SyncStateLocalOnly SyncState = "local_only"
)

// ToProto converts SyncState to guildhall.v1.SyncState.
func (s SyncState) ToProto() v1.SyncState {
	switch s {
	case SyncStateSynced:
		return v1.SyncState_SYNC_STATE_SYNCED
	case SyncStatePending:
		return v1.SyncState_SYNC_STATE_PENDING
	case SyncStateConflict:
		return v1.SyncState_SYNC_STATE_CONFLICT
	case SyncStateLocalOnly:
		return v1.SyncState_SYNC_STATE_LOCAL_ONLY
	default:
		return v1.SyncState_SYNC_STATE_UNSPECIFIED
	}
}

// ParseSyncState normalizes a DB `sync_state` value.
func ParseSyncState(s string) SyncState {
	switch strings.TrimSpace(strings.ToLower(s)) {
	case string(SyncStateSynced):
		return SyncStateSynced
	case string(SyncStatePending):
		return SyncStatePending
	case string(SyncStateConflict):
		return SyncStateConflict
	case string(SyncStateLocalOnly):
		return SyncStateLocalOnly
	default:
		return SyncStateLocalOnly
	}
}

// SyncChoice selects how a field-level sync conflict is resolved.
type SyncChoice string

const (
	ChoiceLocal  SyncChoice = "local"
	ChoiceRemote SyncChoice = "remote"
	ChoiceCustom SyncChoice = "custom"
)

// ChoiceFromProto converts guildhall.v1.SyncChoice to SyncChoice.
func ChoiceFromProto(c v1.SyncChoice) (SyncChoice, error) {
	switch c {
	case v1.SyncChoice_SYNC_CHOICE_LOCAL:
		return ChoiceLocal, nil
	case v1.SyncChoice_SYNC_CHOICE_REMOTE:
		return ChoiceRemote, nil
	default:
		return "", newError(ErrInvalidArgument, fmt.Sprintf("invalid sync choice %v", c), nil)
	}
}

// SyncConflict describes one field that diverged concurrently between Guild Hall and Feishu Base.
type SyncConflict struct {
	Field      string `json:"field"`
	LocalJSON  string `json:"local_json"`
	RemoteJSON string `json:"remote_json"`
	BaseJSON   string `json:"base_json"`
}

// ToProto converts SyncConflict to *guildhallv1.SyncConflict.
func (c SyncConflict) ToProto() *v1.SyncConflict {
	return &v1.SyncConflict{
		Field:      c.Field,
		LocalJson:  c.LocalJSON,
		RemoteJson: c.RemoteJSON,
		BaseJson:   c.BaseJSON,
	}
}

// BoardCard represents one row of SQLite table `board_card`.
type BoardCard struct {
	BacklogItemID string
	Column        string
	SortKey       string
	Version       int64
}

// ToProto converts BoardCard to *guildhallv1.BoardCard.
func (c BoardCard) ToProto() *v1.BoardCard {
	return &v1.BoardCard{
		BacklogItemId: c.BacklogItemID,
		Column:        c.Column,
		SortKey:       c.SortKey,
		Version:       c.Version,
	}
}

// Item represents one backlog item (`backlog_item` joined with `board_card`).
type Item struct {
	ID              string
	ProjectID       string
	Key             string
	Title           string
	Fields          map[string]any
	FieldsJSON      string
	Version         int64
	FeishuRecordID  string
	SyncState       SyncState
	Conflicts       []SyncConflict
	UpdatedBy       string
	UpdatedAt       int64 // ms UTC
	Card            *BoardCard
	ChangedInFeishu bool   // amber "Changed in Feishu" metadata (Master Plan 7.9, C25)
	LastSyncError   string // scrubbed error detail if last sync attempt failed
}

// ToProto converts Item to *guildhallv1.BacklogItem.
func (it Item) ToProto() *v1.BacklogItem {
	fieldsJSON := it.FieldsJSON
	if fieldsJSON == "" && it.Fields != nil {
		if raw, err := CanonicalJSONBytes(it.Fields); err == nil {
			fieldsJSON = string(raw)
		}
	}
	title := it.Title
	if title == "" && it.Fields != nil {
		if t, ok := it.Fields["title"].(string); ok {
			title = t
		}
	}
	conflicts := make([]*v1.SyncConflict, 0, len(it.Conflicts))
	for _, c := range it.Conflicts {
		conflicts = append(conflicts, c.ToProto())
	}
	out := &v1.BacklogItem{
		Id:             it.ID,
		ProjectId:      it.ProjectID,
		Key:            it.Key,
		Title:          title,
		FieldsJson:     fieldsJSON,
		Version:        it.Version,
		FeishuRecordId: it.FeishuRecordID,
		SyncState:      it.SyncState.ToProto(),
		Conflicts:      conflicts,
		UpdatedBy:      it.UpdatedBy,
		UpdatedAt:      it.UpdatedAt,
	}
	if it.Card != nil {
		out.Card = it.Card.ToProto()
	}
	return out
}

// syncBaseEnvelope is stored inside `backlog_item.sync_base` (TEXT column in 0001_init.sql) to
// persist the 3-way merge ancestor, active field conflicts, failure counters, and "Changed in
// Feishu" metadata with zero schema migrations (ADR 0215).
type syncBaseEnvelope struct {
	SchemaVersion   int            `json:"_v"`
	BaseFields      map[string]any `json:"base_fields,omitempty"`
	BaseColumn      string         `json:"base_column,omitempty"`
	BaseSortKey     string         `json:"base_sort_key,omitempty"`
	Conflicts       []SyncConflict `json:"conflicts,omitempty"`
	LastSyncedAt    int64          `json:"last_synced_at,omitempty"`
	LastError       string         `json:"last_error,omitempty"`
	ConsecFails     int            `json:"consecutive_failures,omitempty"`
	ChangedInFeishu bool           `json:"changed_in_feishu,omitempty"`
}

func newSyncBaseEnvelope() syncBaseEnvelope {
	return syncBaseEnvelope{
		SchemaVersion: 1,
		BaseFields:    map[string]any{},
	}
}

func decodeSyncBase(raw string) syncBaseEnvelope {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return newSyncBaseEnvelope()
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &probe); err != nil {
		return newSyncBaseEnvelope()
	}
	if _, hasVer := probe["_v"]; hasVer {
		var env syncBaseEnvelope
		if err := json.Unmarshal([]byte(trimmed), &env); err == nil && env.SchemaVersion > 0 {
			if env.BaseFields == nil {
				env.BaseFields = map[string]any{}
			}
			return env
		}
	}
	// Legacy/seed compatibility: plain JSON object treated directly as BaseFields.
	var flat map[string]any
	if err := json.Unmarshal([]byte(trimmed), &flat); err != nil || flat == nil {
		return newSyncBaseEnvelope()
	}
	env := newSyncBaseEnvelope()
	env.BaseFields = flat
	if col, ok := flat["column"].(string); ok {
		env.BaseColumn = col
	}
	if sk, ok := flat["sort_key"].(string); ok {
		env.BaseSortKey = sk
	}
	return env
}

func encodeSyncBase(env syncBaseEnvelope) (string, error) {
	if env.SchemaVersion <= 0 {
		env.SchemaVersion = 1
	}
	if env.BaseFields == nil {
		env.BaseFields = map[string]any{}
	}
	if len(env.Conflicts) > 1 {
		slices.SortFunc(env.Conflicts, func(a, b SyncConflict) int {
			return strings.Compare(a.Field, b.Field)
		})
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return "", fmt.Errorf("backlog: marshal sync_base: %w", err)
	}
	return string(raw), nil
}

// Canonical system/progress field names owned by Guild Hall (`--as bot` in Feishu Base).
const (
	FieldGHItemID       = "gh_item_id"
	FieldGHProjectID    = "gh_project_id"
	FieldGHKey          = "gh_key"
	FieldGHVersion      = "gh_version"
	FieldGHSyncState    = "gh_sync_state"
	FieldGHProgress     = "gh_progress"
	FieldGHThreadStatus = "gh_thread_status"
	FieldGHBuildStatus  = "gh_build_status"
	FieldGHRunCount     = "gh_run_count"
	FieldGHPRURL        = "gh_pr_url"
	FieldGHUpdatedAt    = "gh_updated_at"

	FieldTitle   = "title"
	FieldColumn  = "column"
	FieldSortKey = "sort_key"
)

// IsBotProgressField reports whether fieldName is a Guild Hall progress/status mirror field that
// must be written with `--as bot` rather than `--as user` (Dev Plan §13, WP-126).
func IsBotProgressField(fieldName string) bool {
	return strings.HasPrefix(fieldName, "gh_")
}

// PatchIsBotOnly reports whether patch modifies exclusively bot-owned progress/status fields.
func PatchIsBotOnly(patch map[string]any) bool {
	if len(patch) == 0 {
		return false
	}
	for k := range patch {
		if !IsBotProgressField(k) {
			return false
		}
	}
	return true
}

// Service input types.

// ListItemsFilter filters BacklogService.ListItems.
type ListItemsFilter struct {
	ProjectID string
	Query     string
	Column    string
	PageToken string
	PageSize  int
}

// ListItemsResult is returned by Service.ListItems.
type ListItemsResult struct {
	Items         []Item
	NextPageToken string
}

// CreateItemInput creates a new backlog item and board card.
type CreateItemInput struct {
	ActorID        string
	ProjectID      string
	Key            string // optional; auto-generated per project (REQ-0001...) when empty
	Title          string
	Fields         map[string]any
	Column         string // defaults to "todo"
	IdempotencyKey string
}

// UpdateItemInput patches an existing backlog item with optimistic locking (`ExpectedVersion`).
type UpdateItemInput struct {
	ActorID         string
	ID              string
	ExpectedVersion int64
	Patch           map[string]any
	IdempotencyKey  string
}

// MoveCardInput moves a board card into Column before BeforeID (empty = end of column).
type MoveCardInput struct {
	ActorID         string
	ID              string
	Column          string
	BeforeID        string // empty = append to end of column
	ExpectedVersion int64
	IdempotencyKey  string
}

// ResolveConflictInput resolves one conflicting field of a backlog item.
type ResolveConflictInput struct {
	ActorID         string
	ID              string
	Field           string
	Choice          SyncChoice
	CustomValueJSON string // required when Choice == ChoiceCustom
	IdempotencyKey  string
}

// DefaultColumn is used when CreateItem omits a column.
const DefaultColumn = "todo"

// DefaultPageSize is the default ListItems page size (covers 50-card boards in a single page).
const DefaultPageSize = 100

// MaxPageSize caps ListItems pagination.
const MaxPageSize = 500

func cloneMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = deepCloneAny(v)
	}
	return out
}

func deepCloneAny(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return cloneMap(x)
	case []any:
		cp := make([]any, len(x))
		for i, e := range x {
			cp[i] = deepCloneAny(e)
		}
		return cp
	case map[string]string:
		return maps.Clone(x)
	case []string:
		return slices.Clone(x)
	default:
		return v
	}
}
