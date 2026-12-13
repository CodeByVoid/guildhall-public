package onduty

import (
	"fmt"
	"strings"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

// Canonical rotation modes, slot kinds, roster states, and defaults (Dev Plan §3.4, §3.5.1, R32).
const (
	RotationWeekly = "weekly"
	RotationCustom = "custom"

	SlotKindPrimary = "primary"
	SlotKindBackup  = "backup"

	RosterStateOK   = "ok"
	RosterStateNone = "none"
	RosterStateGap  = "gap"

	StatusActive = "active"
	StatusNone   = "none"

	DefaultTimezone       = "hub_local"
	DefaultHandoffTime    = "09:00"
	MaterializeWeeksAhead = 8
	GapWarningHorizonDays = 14

	TopicHub          = "hub"
	EventOnDutyChange = "onduty.changed"

	AuditActionRosterSaved = "onduty.roster_saved"
	AuditActionChanged     = "onduty.changed"
)

// WeeklyConfig is stored in on_duty_roster.rotation_json for weekly rotations (0003_v6.sql).
type WeeklyConfig struct {
	StartDate string   `json:"start_date"`
	Primary   []string `json:"primary"`
	Backup    []string `json:"backup,omitempty"`
}

// Roster mirrors SQLite table `on_duty_roster` and guildhall.v1.OnDutyRoster.
type Roster struct {
	ID                     string
	Name                   string
	Timezone               string
	Rotation               string // "weekly" | "custom"
	HandoffTime            string // "HH:MM" in Timezone
	Enabled                bool
	Version                int64
	WeeklyStartDate        string
	WeeklyPrimaryMemberIDs []string
	WeeklyBackupMemberIDs  []string
	UpdatedBy              string
	UpdatedAt              *int64
}

// Slot mirrors SQLite table `on_duty_slot` and guildhall.v1.OnDutySlot.
type Slot struct {
	ID         string
	RosterID   string
	MemberID   string
	MemberName string
	Kind       string // "primary" | "backup"
	StartsAt   int64  // ms UTC
	EndsAt     int64  // ms UTC
}

// Person describes one member currently holding an on-duty slot.
type Person struct {
	MemberID     string
	Name         string
	FeishuOpenID string
	Language     string
	Until        int64 // ms UTC
}

// NowState is the resolved on-duty state at a point in time (GetOnDutyNow / HubStatus.on_duty).
// When no roster exists or no active primary covers the current time, Primary is nil and
// EffectiveStatus() returns "none" (while RosterState distinguishes "none" vs "gap").
type NowState struct {
	RosterID         string
	RosterConfigured bool
	RosterState      string // "ok" | "none" | "gap"
	Primary          *Person
	Backup           *Person
	NextHandoffAt    int64 // ms UTC; 0 when no upcoming transition is known
}

// EffectiveStatus returns "none" when no roster is configured or during a primary gap,
// and "active" when an active primary currently covers now.
func (n NowState) EffectiveStatus() string {
	if !n.RosterConfigured || n.Primary == nil {
		return StatusNone
	}
	return StatusActive
}

// GapWarning reports a time window with no primary coverage in a saved roster.
type GapWarning struct {
	StartsAt int64  // ms UTC
	EndsAt   int64  // ms UTC
	Message  string // human-readable warning summary
}

// GetRosterResult is returned by Service.GetOnDutyRoster.
type GetRosterResult struct {
	Roster      *Roster
	Slots       []Slot
	GapWarnings []GapWarning
}

// SaveRosterInput is the domain input for Service.SaveOnDutyRoster.
type SaveRosterInput struct {
	ActorID         string
	ClientKind      string
	DeviceID        string
	IdempotencyKey  string
	Roster          Roster
	Slots           []Slot // custom rotation only
	ExpectedVersion int64
}

// SaveRosterResult is returned by Service.SaveOnDutyRoster.
type SaveRosterResult struct {
	Roster      Roster
	Slots       []Slot
	GapWarnings []GapWarning
	ChangedNow  bool
}

// HandoffResult reports the result of one handoff detection tick.
type HandoffResult struct {
	Changed  bool
	Previous NowState
	Current  NowState
}

// RotationFromProto converts guildhall.v1.OnDutyRotation to a canonical string.
func RotationFromProto(r v1.OnDutyRotation) (string, error) {
	switch r {
	case v1.OnDutyRotation_ON_DUTY_ROTATION_WEEKLY:
		return RotationWeekly, nil
	case v1.OnDutyRotation_ON_DUTY_ROTATION_CUSTOM:
		return RotationCustom, nil
	default:
		return "", fieldError("roster.rotation", "invalid_rotation", fmt.Sprintf("unsupported rotation %v", r))
	}
}

// RotationToProto converts a canonical rotation string to guildhall.v1.OnDutyRotation.
func RotationToProto(r string) v1.OnDutyRotation {
	switch strings.ToLower(strings.TrimSpace(r)) {
	case RotationWeekly:
		return v1.OnDutyRotation_ON_DUTY_ROTATION_WEEKLY
	case RotationCustom:
		return v1.OnDutyRotation_ON_DUTY_ROTATION_CUSTOM
	default:
		return v1.OnDutyRotation_ON_DUTY_ROTATION_UNSPECIFIED
	}
}

// SlotKindFromProto converts guildhall.v1.OnDutySlotKind to a canonical string.
func SlotKindFromProto(k v1.OnDutySlotKind) (string, error) {
	switch k {
	case v1.OnDutySlotKind_ON_DUTY_SLOT_KIND_PRIMARY:
		return SlotKindPrimary, nil
	case v1.OnDutySlotKind_ON_DUTY_SLOT_KIND_BACKUP:
		return SlotKindBackup, nil
	default:
		return "", fieldError("slots.kind", "invalid_slot_kind", fmt.Sprintf("unsupported slot kind %v", k))
	}
}

// SlotKindToProto converts a canonical slot kind string to guildhall.v1.OnDutySlotKind.
func SlotKindToProto(k string) v1.OnDutySlotKind {
	switch strings.ToLower(strings.TrimSpace(k)) {
	case SlotKindPrimary:
		return v1.OnDutySlotKind_ON_DUTY_SLOT_KIND_PRIMARY
	case SlotKindBackup:
		return v1.OnDutySlotKind_ON_DUTY_SLOT_KIND_BACKUP
	default:
		return v1.OnDutySlotKind_ON_DUTY_SLOT_KIND_UNSPECIFIED
	}
}

// RosterToProto converts a Roster to *guildhallv1.OnDutyRoster.
func RosterToProto(r Roster) *v1.OnDutyRoster {
	out := &v1.OnDutyRoster{
		Id:                     r.ID,
		Name:                   r.Name,
		Timezone:               r.Timezone,
		Rotation:               RotationToProto(r.Rotation),
		HandoffTime:            r.HandoffTime,
		Enabled:                r.Enabled,
		Version:                r.Version,
		WeeklyStartDate:        r.WeeklyStartDate,
		WeeklyPrimaryMemberIds: append([]string(nil), r.WeeklyPrimaryMemberIDs...),
		WeeklyBackupMemberIds:  append([]string(nil), r.WeeklyBackupMemberIDs...),
		UpdatedBy:              r.UpdatedBy,
	}
	if r.UpdatedAt != nil {
		out.UpdatedAt = proto.Int64(*r.UpdatedAt)
	}
	return out
}

// SlotToProto converts a Slot to *guildhallv1.OnDutySlot.
func SlotToProto(s Slot) *v1.OnDutySlot {
	return &v1.OnDutySlot{
		Id:       s.ID,
		RosterId: s.RosterID,
		Member: &v1.MemberRef{
			MemberId: s.MemberID,
			Name:     s.MemberName,
		},
		Kind:     SlotKindToProto(s.Kind),
		StartsAt: s.StartsAt,
		EndsAt:   s.EndsAt,
	}
}

// NowToProto converts NowState to *guildhallv1.OnDutyNow for admin callers and hub events.
func NowToProto(n NowState) *v1.OnDutyNow {
	return NowToProtoForCaller(n, true)
}

// NowToProtoForCaller converts NowState to *guildhallv1.OnDutyNow, redacting backup and primary
// member_id for non-admin callers per onduty.proto ("Non-admins get the primary's name only").
func NowToProtoForCaller(n NowState, isAdmin bool) *v1.OnDutyNow {
	out := &v1.OnDutyNow{
		RosterConfigured: n.RosterConfigured,
	}
	if n.Primary != nil {
		p := &v1.OnDutyPerson{
			Name:  n.Primary.Name,
			Until: n.Primary.Until,
		}
		if isAdmin {
			p.MemberId = n.Primary.MemberID
		}
		out.Primary = p
	}
	if isAdmin && n.Backup != nil {
		out.Backup = &v1.OnDutyPerson{
			MemberId: n.Backup.MemberID,
			Name:     n.Backup.Name,
			Until:    n.Backup.Until,
		}
	}
	return out
}
