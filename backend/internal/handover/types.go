package handover

import (
	"fmt"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// Canonical handover reasons, states, item kinds, item states, actions, topics, events,
// audit actions, and alert kinds (migration 0003_v6.sql, handover.proto, Master Plan C7, R31, R53).
const (
	ReasonDeactivation = "deactivation"
	ReasonRoleRemoved  = "role_removed"
	ReasonManual       = "manual"

	StateOpen      = "open"
	StateCompleted = "completed"

	// All 10 SQLite handover_item.kind values covering all 9 WP-183 owned-resource categories
	// (pending approvals and release sign-offs are stored as distinct kinds matching handover.proto).
	KindAutomation       = "automation"
	KindApproval         = "approval"
	KindSignoff          = "signoff"
	KindOnDutySlot       = "on_duty_slot"
	KindProviderLogin    = "provider_login"
	KindWallPairing      = "wall_pairing"
	KindLock             = "lock"
	KindDevinfoRecipient = "devinfo_recipient"
	KindFeishuGroup      = "feishu_group"
	KindBuildNode        = "build_node"

	ItemStateTodo       = "todo"
	ItemStateReassigned = "reassigned"
	ItemStateClosed     = "closed"
	ItemStateWaived     = "waived"

	ActionReassign = "reassign"
	ActionClose    = "close"
	ActionWaive    = "waive"

	TopicHub = "hub"

	EventHandoverStarted      = "handover.started"
	EventHandoverItemResolved = "handover.item_resolved"
	EventHandoverCompleted    = "handover.completed"

	AuditActionStarted         = "handover.started"
	AuditActionItemResolved    = "handover.item_resolved"
	AuditActionItemRefused     = "handover.item_resolve_refused"
	AuditActionCompleted       = "handover.completed"
	AuditActionOverdueReminded = "handover.overdue_reminded"

	AlertKindOpen    = "handover_open"
	AlertKindOverdue = "handover_overdue"
	AlertSource      = "handover"

	// DefaultOverdueAfter is the duration after which an unresolved handover item raises a
	// warning reminder alert (WP-183 step 5 & Master Plan C7: 7 days).
	DefaultOverdueAfter = 7 * 24 * time.Hour

	// DefaultListLimit is the default maximum number of handovers returned by ListHandovers.
	DefaultListLimit = 100

	// MaxListLimit caps ListHandovers page size.
	MaxListLimit = 500

	// HeaderStartHandover is an optional Connect request header on AdminService.GetHandover
	// enabling WP-183 step 2's `start: true` manual trigger without modifying frozen handover.proto
	// (ADR 0305).
	HeaderStartHandover = "X-GuildHall-Start-Handover"

	// AutoCloseMissingNote is the canonical Master Plan 7.13 note written when an item's target
	// disappears before resolution.
	AutoCloseMissingNote = "No longer exists"
)

// OpenAlertDedupeKey returns the deterministic alert dedupe_key for an open handover info alert.
func OpenAlertDedupeKey(handoverID string) string {
	return AlertKindOpen + ":" + handoverID
}

// OverdueAlertDedupeKey returns the deterministic alert dedupe_key for an overdue (> 7 d) warning alert.
func OverdueAlertDedupeKey(handoverID string) string {
	return AlertKindOverdue + ":" + handoverID
}

// Handover mirrors SQLite table `handover` (0003_v6.sql) and guildhall.v1.Handover.
type Handover struct {
	ID          string
	MemberID    string
	MemberName  string
	Reason      string // "deactivation" | "role_removed" | "manual"
	StartedBy   string
	StartedAt   int64  // ms UTC
	State       string // "open" | "completed"
	CompletedAt *int64
	Items       []Item
	OpenItems   int32
}

// Item mirrors SQLite table `handover_item` (0003_v6.sql) and guildhall.v1.HandoverItem.
type Item struct {
	ID              string
	HandoverID      string
	Kind            string
	Ref             string
	Summary         string
	SuggestedTo     string
	SuggestedToName string
	State           string // "todo" | "reassigned" | "closed" | "waived"
	ResolvedTo      string
	ResolvedToName  string
	ResolvedBy      string
	ResolvedAt      *int64
	Note            string
}

// StartInput specifies an explicit or manual handover start.
type StartInput struct {
	ActorID       string
	ClientKind    identity.ClientKind
	DeviceID      string
	MemberID      string
	Reason        string // defaults to ReasonManual when empty
	RevokedGrants []identity.RoleGrant
	ScopeFilter   string // optional scope filter for role_removed (e.g. "project:<id>", "department:<id>")
	SkipAuthCheck bool   // internal/system callers (e.g. role-revocation hook)
}

// RoleRemovedInput describes a role revocation that may require starting a scoped handover.
type RoleRemovedInput struct {
	ActorID  string
	MemberID string
	Role     identity.Role
	Scope    string
	Reason   string
}

// GetHandoverInput specifies Service.GetHandover.
// When Start is true and MemberID has no open handover, a manual handover is started (WP-183 step 2).
type GetHandoverInput struct {
	ActorID    string
	ClientKind identity.ClientKind
	DeviceID   string
	HandoverID string
	MemberID   string
	Start      bool
}

// ListHandoversFilter filters Service.ListHandovers.
type ListHandoversFilter struct {
	MemberID string
	State    string // "" (all), "open", "completed"
	Limit    int
}

// ResolveItemInput specifies Service.ResolveHandoverItem.
type ResolveItemInput struct {
	ActorID        string
	ClientKind     identity.ClientKind
	DeviceID       string
	IdempotencyKey string
	ItemID         string
	Action         string // "reassign" | "close" | "waive"
	ToMemberID     string
	Note           string
}

// ResolveItemResult is returned by Service.ResolveHandoverItem.
type ResolveItemResult struct {
	Item          Item
	HandoverState string // "open" | "completed"
	OpenItems     int32
	Completed     bool
}

// ReminderSweepResult summarizes one SweepOverdueReminders pass.
type ReminderSweepResult struct {
	Checked       int
	OverdueRaised []string // handover IDs for which a warning reminder was raised/refreshed
}

// ReconcileResult summarizes one ReconcileAutoClosed pass.
type ReconcileResult struct {
	HandoverID string
	AutoClosed []Item
	Completed  bool
}

func validReason(r string) bool {
	return r == ReasonDeactivation || r == ReasonRoleRemoved || r == ReasonManual
}

func validAction(a string) bool {
	return a == ActionReassign || a == ActionClose || a == ActionWaive
}

func validItemKind(k string) bool {
	switch k {
	case KindAutomation, KindApproval, KindSignoff, KindOnDutySlot, KindProviderLogin,
		KindWallPairing, KindLock, KindDevinfoRecipient, KindFeishuGroup, KindBuildNode:
		return true
	default:
		return false
	}
}

// ReasonToProto converts a canonical DB reason string to guildhall.v1.HandoverReason.
func ReasonToProto(r string) v1.HandoverReason {
	switch strings.ToLower(strings.TrimSpace(r)) {
	case ReasonDeactivation:
		return v1.HandoverReason_HANDOVER_REASON_DEACTIVATION
	case ReasonRoleRemoved:
		return v1.HandoverReason_HANDOVER_REASON_ROLE_REMOVED
	case ReasonManual:
		return v1.HandoverReason_HANDOVER_REASON_MANUAL
	default:
		return v1.HandoverReason_HANDOVER_REASON_UNSPECIFIED
	}
}

// ReasonFromProto converts guildhall.v1.HandoverReason to a canonical DB reason string.
func ReasonFromProto(r v1.HandoverReason) (string, error) {
	switch r {
	case v1.HandoverReason_HANDOVER_REASON_DEACTIVATION:
		return ReasonDeactivation, nil
	case v1.HandoverReason_HANDOVER_REASON_ROLE_REMOVED:
		return ReasonRoleRemoved, nil
	case v1.HandoverReason_HANDOVER_REASON_MANUAL:
		return ReasonManual, nil
	default:
		return "", newError(ErrInvalidArgument, fmt.Sprintf("unsupported handover reason %v", r), nil)
	}
}

// StateToProto converts a canonical DB handover state string to guildhall.v1.HandoverState.
func StateToProto(st string) v1.HandoverState {
	switch strings.ToLower(strings.TrimSpace(st)) {
	case StateOpen:
		return v1.HandoverState_HANDOVER_STATE_OPEN
	case StateCompleted:
		return v1.HandoverState_HANDOVER_STATE_COMPLETED
	default:
		return v1.HandoverState_HANDOVER_STATE_UNSPECIFIED
	}
}

// StateFromProto converts guildhall.v1.HandoverState to a canonical DB state string.
func StateFromProto(st v1.HandoverState) (string, error) {
	switch st {
	case v1.HandoverState_HANDOVER_STATE_OPEN:
		return StateOpen, nil
	case v1.HandoverState_HANDOVER_STATE_COMPLETED:
		return StateCompleted, nil
	default:
		return "", newError(ErrInvalidArgument, fmt.Sprintf("unsupported handover state %v", st), nil)
	}
}

// ItemKindToProto converts a canonical DB item kind string to guildhall.v1.HandoverItemKind.
func ItemKindToProto(k string) v1.HandoverItemKind {
	switch strings.ToLower(strings.TrimSpace(k)) {
	case KindAutomation:
		return v1.HandoverItemKind_HANDOVER_ITEM_KIND_AUTOMATION
	case KindApproval:
		return v1.HandoverItemKind_HANDOVER_ITEM_KIND_APPROVAL
	case KindSignoff:
		return v1.HandoverItemKind_HANDOVER_ITEM_KIND_SIGNOFF
	case KindOnDutySlot:
		return v1.HandoverItemKind_HANDOVER_ITEM_KIND_ON_DUTY_SLOT
	case KindProviderLogin:
		return v1.HandoverItemKind_HANDOVER_ITEM_KIND_PROVIDER_LOGIN
	case KindWallPairing:
		return v1.HandoverItemKind_HANDOVER_ITEM_KIND_WALL_PAIRING
	case KindLock:
		return v1.HandoverItemKind_HANDOVER_ITEM_KIND_LOCK
	case KindDevinfoRecipient:
		return v1.HandoverItemKind_HANDOVER_ITEM_KIND_DEVINFO_RECIPIENT
	case KindFeishuGroup:
		return v1.HandoverItemKind_HANDOVER_ITEM_KIND_FEISHU_GROUP
	case KindBuildNode:
		return v1.HandoverItemKind_HANDOVER_ITEM_KIND_BUILD_NODE
	default:
		return v1.HandoverItemKind_HANDOVER_ITEM_KIND_UNSPECIFIED
	}
}

// ItemKindFromProto converts guildhall.v1.HandoverItemKind to a canonical DB item kind string.
func ItemKindFromProto(k v1.HandoverItemKind) (string, error) {
	switch k {
	case v1.HandoverItemKind_HANDOVER_ITEM_KIND_AUTOMATION:
		return KindAutomation, nil
	case v1.HandoverItemKind_HANDOVER_ITEM_KIND_APPROVAL:
		return KindApproval, nil
	case v1.HandoverItemKind_HANDOVER_ITEM_KIND_SIGNOFF:
		return KindSignoff, nil
	case v1.HandoverItemKind_HANDOVER_ITEM_KIND_ON_DUTY_SLOT:
		return KindOnDutySlot, nil
	case v1.HandoverItemKind_HANDOVER_ITEM_KIND_PROVIDER_LOGIN:
		return KindProviderLogin, nil
	case v1.HandoverItemKind_HANDOVER_ITEM_KIND_WALL_PAIRING:
		return KindWallPairing, nil
	case v1.HandoverItemKind_HANDOVER_ITEM_KIND_LOCK:
		return KindLock, nil
	case v1.HandoverItemKind_HANDOVER_ITEM_KIND_DEVINFO_RECIPIENT:
		return KindDevinfoRecipient, nil
	case v1.HandoverItemKind_HANDOVER_ITEM_KIND_FEISHU_GROUP:
		return KindFeishuGroup, nil
	case v1.HandoverItemKind_HANDOVER_ITEM_KIND_BUILD_NODE:
		return KindBuildNode, nil
	default:
		return "", newError(ErrInvalidArgument, fmt.Sprintf("unsupported handover item kind %v", k), nil)
	}
}

// ItemStateToProto converts a canonical DB item state string to guildhall.v1.HandoverItemState.
func ItemStateToProto(st string) v1.HandoverItemState {
	switch strings.ToLower(strings.TrimSpace(st)) {
	case ItemStateTodo:
		return v1.HandoverItemState_HANDOVER_ITEM_STATE_TODO
	case ItemStateReassigned:
		return v1.HandoverItemState_HANDOVER_ITEM_STATE_REASSIGNED
	case ItemStateClosed:
		return v1.HandoverItemState_HANDOVER_ITEM_STATE_CLOSED
	case ItemStateWaived:
		return v1.HandoverItemState_HANDOVER_ITEM_STATE_WAIVED
	default:
		return v1.HandoverItemState_HANDOVER_ITEM_STATE_UNSPECIFIED
	}
}

// ActionFromProto converts guildhall.v1.HandoverAction to a canonical action string.
func ActionFromProto(a v1.HandoverAction) (string, error) {
	switch a {
	case v1.HandoverAction_HANDOVER_ACTION_REASSIGN:
		return ActionReassign, nil
	case v1.HandoverAction_HANDOVER_ACTION_CLOSE:
		return ActionClose, nil
	case v1.HandoverAction_HANDOVER_ACTION_WAIVE:
		return ActionWaive, nil
	default:
		return "", newError(ErrInvalidArgument, fmt.Sprintf("unsupported handover action %v", a), nil)
	}
}

// ActionToProto converts a canonical action string to guildhall.v1.HandoverAction.
func ActionToProto(a string) v1.HandoverAction {
	switch strings.ToLower(strings.TrimSpace(a)) {
	case ActionReassign:
		return v1.HandoverAction_HANDOVER_ACTION_REASSIGN
	case ActionClose:
		return v1.HandoverAction_HANDOVER_ACTION_CLOSE
	case ActionWaive:
		return v1.HandoverAction_HANDOVER_ACTION_WAIVE
	default:
		return v1.HandoverAction_HANDOVER_ACTION_UNSPECIFIED
	}
}

// ItemToProto converts a domain Item to *guildhallv1.HandoverItem.
func ItemToProto(it Item) *v1.HandoverItem {
	out := &v1.HandoverItem{
		Id:         it.ID,
		HandoverId: it.HandoverID,
		Kind:       ItemKindToProto(it.Kind),
		Ref:        it.Ref,
		Summary:    it.Summary,
		State:      ItemStateToProto(it.State),
		ResolvedBy: it.ResolvedBy,
		Note:       it.Note,
	}
	if it.SuggestedTo != "" {
		out.SuggestedTo = &v1.MemberRef{
			MemberId: it.SuggestedTo,
			Name:     it.SuggestedToName,
		}
	}
	if it.ResolvedTo != "" {
		out.ResolvedTo = &v1.MemberRef{
			MemberId: it.ResolvedTo,
			Name:     it.ResolvedToName,
		}
	}
	if it.ResolvedAt != nil {
		out.ResolvedAt = proto.Int64(*it.ResolvedAt)
	}
	return out
}

// HandoverToProto converts a domain Handover to *guildhallv1.Handover.
func HandoverToProto(h Handover) *v1.Handover {
	items := make([]*v1.HandoverItem, 0, len(h.Items))
	var open int32
	for _, it := range h.Items {
		items = append(items, ItemToProto(it))
		if it.State == ItemStateTodo {
			open++
		}
	}
	if h.OpenItems > open {
		open = h.OpenItems
	}
	out := &v1.Handover{
		Id:        h.ID,
		Member:    &v1.MemberRef{MemberId: h.MemberID, Name: h.MemberName},
		Reason:    ReasonToProto(h.Reason),
		StartedBy: h.StartedBy,
		StartedAt: h.StartedAt,
		State:     StateToProto(h.State),
		Items:     items,
		OpenItems: open,
	}
	if h.CompletedAt != nil {
		out.CompletedAt = proto.Int64(*h.CompletedAt)
	}
	return out
}
