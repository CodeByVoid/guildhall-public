package alerts

import (
	"fmt"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
)

// Canonical alert severities, states, escalation levels, topics, events, and audit actions
// (Dev Plan §3.4, §3.14, §3.15, Master Plan Part 20 C24, R16, R32).
const (
	SeverityInfo     = "info"
	SeverityWarning  = "warning"
	SeverityCritical = "critical"

	StateOpen     = "open"
	StateAcked    = "acked"
	StateResolved = "resolved"
	StateAll      = "all"

	EscalationPrimary   = 0
	EscalationBackup    = 1
	EscalationAllAdmins = 2

	DefaultDedupeWindow           = 30 * time.Minute
	DefaultCriticalEscalateAfter  = 10 * time.Minute
	DefaultWarningEscalateAfter   = 30 * time.Minute
	DefaultAllAdminsEscalateAfter = 10 * time.Minute
	DefaultMaxCardsPerHour        = 20
	DefaultResolvedKeepDays       = 365
	DefaultListPageSize           = 50
	MaxListPageSize               = 200
	MaxResolveNoteRunes           = 500

	TopicHub = "hub"

	EventAlertRaised   = "alert.raised"
	EventAlertAcked    = "alert.acked"
	EventAlertAssigned = "alert.assigned"
	EventAlertResolved = "alert.resolved"
	EventAlertCleared  = "alert.cleared"
	EventAlertRouted   = "alert.routed"

	AuditActionRaised     = "alert.raised"
	AuditActionEscalated  = "alert.escalated"
	AuditActionAcked      = "alert.acked"
	AuditActionAckRefused = "alert.ack_refused"
	AuditActionAssigned   = "alert.assigned"
	AuditActionResolved   = "alert.resolved"
)

// Alert mirrors SQLite table `alert` (migration 0003_v6.sql) and guildhall.v1.Alert.
type Alert struct {
	ID               string
	Kind             string
	Severity         string // "info" | "warning" | "critical"
	Source           string
	SubjectRef       string
	TitleKey         string
	Params           map[string]string
	CreatedAt        int64 // ms UTC
	LastSeenAt       int64 // ms UTC
	Count            int32
	RoutedTo         string
	RoutedToName     string
	EscalationLevel  int32 // 0 primary, 1 backup, 2 all admins
	NextEscalationAt *int64
	AssignedTo       string
	AssignedToName   string
	AckedBy          string
	AckedByName      string
	AckedAt          *int64
	ResolvedBy       string
	ResolvedByName   string
	ResolvedAt       *int64
	Note             string
	DedupeKey        string
}

// State derives the alert lifecycle state ("open", "acked", or "resolved").
func (a Alert) State() string {
	if a.ResolvedAt != nil {
		return StateResolved
	}
	if a.AckedAt != nil {
		return StateAcked
	}
	return StateOpen
}

// Counts aggregates open (unresolved) alerts by severity and acknowledgement state.
type Counts struct {
	Open           int32
	Critical       int32
	Warning        int32
	Info           int32
	Unacknowledged int32
}

// RaiseInput is the canonical input to Service.Raise.
type RaiseInput struct {
	Kind       string
	Severity   string // optional; defaults to catalogue DefaultSeverity
	Source     string // optional; defaults to catalogue DefaultSource
	SubjectRef string
	TitleKey   string            // optional; defaults to catalogue TitleKey
	DedupeKey  string            // optional; defaults to kind[:subject_ref]
	Params     map[string]string // optional string ICU params
	Detail     map[string]any    // optional structured detail merged into params
}

// RaiseResult reports the outcome of Service.Raise.
type RaiseResult struct {
	Alert        Alert
	Deduplicated bool
	Reopened     bool
	SeverityRose bool
	Notified     bool
	Recipients   []string
}

// ListFilter filters Service.ListAlerts.
type ListFilter struct {
	State        string   // "" (default unresolved: open+acked), "open", "acked", "resolved", "all"
	Severities   []string // optional subset of info, warning, critical
	Kinds        []string // optional subset of alert kinds
	AssignedTo   string   // optional member ID or "me"
	AssignedToMe bool     // convenience shorthand for AssignedTo = caller
	Query        string   // case-insensitive search over kind/title/subject/source/note/params
	PageToken    string
	PageSize     int
}

// ListResult holds one page of alerts and live open-alert counts.
type ListResult struct {
	Alerts        []Alert
	Counts        Counts
	NextPageToken string
}

// AckInput specifies an alert acknowledgement from RPC or Feishu card callback.
type AckInput struct {
	AlertID        string
	ActorID        string
	Note           *string
	ClientKind     string // e.g. "macos", "ios", "h5", "feishu"
	DeviceID       string
	IdempotencyKey string
}

// AssignInput specifies an alert assignment.
type AssignInput struct {
	AlertID        string
	ActorID        string
	ToMemberID     string
	Note           *string
	ClientKind     string
	DeviceID       string
	IdempotencyKey string
}

// ResolveInput specifies a human alert resolution (note required, 1..500 chars).
type ResolveInput struct {
	AlertID        string
	ActorID        string
	Note           string
	ClientKind     string
	DeviceID       string
	IdempotencyKey string
}

// EscalationEvent describes one escalation performed during TickEscalations.
type EscalationEvent struct {
	AlertID    string
	FromLevel  int32
	ToLevel    int32
	Step       string // "backup" | "all_admins"
	Recipients []string
}

// EscalationTickResult summarizes one escalation sweep tick.
type EscalationTickResult struct {
	Checked   int
	Escalated []EscalationEvent
}

func validSeverity(s string) bool {
	return s == SeverityInfo || s == SeverityWarning || s == SeverityCritical
}

func severityRank(s string) int {
	switch s {
	case SeverityInfo:
		return 1
	case SeverityWarning:
		return 2
	case SeverityCritical:
		return 3
	default:
		return 0
	}
}

// SeverityFromProto converts guildhall.v1.AlertSeverity to a canonical string.
func SeverityFromProto(s v1.AlertSeverity) (string, error) {
	switch s {
	case v1.AlertSeverity_ALERT_SEVERITY_INFO:
		return SeverityInfo, nil
	case v1.AlertSeverity_ALERT_SEVERITY_WARNING:
		return SeverityWarning, nil
	case v1.AlertSeverity_ALERT_SEVERITY_CRITICAL:
		return SeverityCritical, nil
	default:
		return "", fieldError("severity", "invalid_severity", fmt.Sprintf("unsupported alert severity %v", s))
	}
}

// SeverityToProto converts a canonical severity string to guildhall.v1.AlertSeverity.
func SeverityToProto(s string) v1.AlertSeverity {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case SeverityInfo:
		return v1.AlertSeverity_ALERT_SEVERITY_INFO
	case SeverityWarning:
		return v1.AlertSeverity_ALERT_SEVERITY_WARNING
	case SeverityCritical:
		return v1.AlertSeverity_ALERT_SEVERITY_CRITICAL
	default:
		return v1.AlertSeverity_ALERT_SEVERITY_UNSPECIFIED
	}
}

// StateFromProto converts guildhall.v1.AlertState to a filter string.
func StateFromProto(st v1.AlertState) (string, error) {
	switch st {
	case v1.AlertState_ALERT_STATE_UNSPECIFIED:
		return "", nil
	case v1.AlertState_ALERT_STATE_OPEN:
		return StateOpen, nil
	case v1.AlertState_ALERT_STATE_ACKED:
		return StateAcked, nil
	case v1.AlertState_ALERT_STATE_RESOLVED:
		return StateResolved, nil
	case v1.AlertState_ALERT_STATE_ALL:
		return StateAll, nil
	default:
		return "", fieldError("state", "invalid_state", fmt.Sprintf("unsupported alert state %v", st))
	}
}

// StateToProto converts an alert lifecycle state string to guildhall.v1.AlertState.
func StateToProto(st string) v1.AlertState {
	switch st {
	case StateOpen:
		return v1.AlertState_ALERT_STATE_OPEN
	case StateAcked:
		return v1.AlertState_ALERT_STATE_ACKED
	case StateResolved:
		return v1.AlertState_ALERT_STATE_RESOLVED
	case StateAll:
		return v1.AlertState_ALERT_STATE_ALL
	default:
		return v1.AlertState_ALERT_STATE_UNSPECIFIED
	}
}

// AlertToProto converts an Alert to *guildhallv1.Alert.
func AlertToProto(a Alert) *v1.Alert {
	out := &v1.Alert{
		Id:              a.ID,
		Kind:            a.Kind,
		Severity:        SeverityToProto(a.Severity),
		State:           StateToProto(a.State()),
		Source:          a.Source,
		SubjectRef:      a.SubjectRef,
		TitleKey:        a.TitleKey,
		CreatedAt:       a.CreatedAt,
		LastSeenAt:      a.LastSeenAt,
		Count:           a.Count,
		EscalationLevel: a.EscalationLevel,
		Note:            a.Note,
		DedupeKey:       a.DedupeKey,
	}
	if len(a.Params) > 0 {
		out.Params = make(map[string]string, len(a.Params))
		for k, v := range a.Params {
			out.Params[k] = v
		}
	}
	if a.RoutedTo != "" {
		out.RoutedTo = &v1.MemberRef{MemberId: a.RoutedTo, Name: a.RoutedToName}
	}
	if a.AssignedTo != "" {
		out.AssignedTo = &v1.MemberRef{MemberId: a.AssignedTo, Name: a.AssignedToName}
	}
	if a.AckedBy != "" {
		out.AckedBy = &v1.MemberRef{MemberId: a.AckedBy, Name: a.AckedByName}
	}
	if a.AckedAt != nil {
		out.AckedAt = proto.Int64(*a.AckedAt)
	}
	if a.ResolvedBy != "" {
		name := a.ResolvedByName
		if name == "" && a.ResolvedBy == "system" {
			name = "System"
		}
		out.ResolvedBy = &v1.MemberRef{MemberId: a.ResolvedBy, Name: name}
	}
	if a.ResolvedAt != nil {
		out.ResolvedAt = proto.Int64(*a.ResolvedAt)
	}
	return out
}

// CountsToProto converts Counts to *guildhallv1.AlertCounts.
func CountsToProto(c Counts) *v1.AlertCounts {
	return &v1.AlertCounts{
		Open:           c.Open,
		Critical:       c.Critical,
		Warning:        c.Warning,
		Info:           c.Info,
		Unacknowledged: c.Unacknowledged,
	}
}

// AlertToCardData converts an Alert into feishu.AlertCardData for bilingual alert.card rendering.
func AlertToCardData(a Alert) feishu.AlertCardData {
	d := feishu.AlertCardData{
		AlertID:      a.ID,
		Kind:         a.Kind,
		Severity:     a.Severity,
		Subject:      a.SubjectRef,
		Source:       a.Source,
		FirstSeen:    time.UnixMilli(a.CreatedAt).UTC(),
		LastSeen:     time.UnixMilli(a.LastSeenAt).UTC(),
		Count:        int(a.Count),
		RoutedToName: a.RoutedToName,
		AckedByID:    a.AckedBy,
		AckedByName:  a.AckedByName,
		ResolvedBy:   a.ResolvedBy,
	}
	if a.EscalationLevel >= EscalationAllAdmins {
		d.RoutedToName = "" // RenderAlertCard displays "All admins" / "所有管理员"
	}
	if a.AckedAt != nil {
		d.AckedAt = time.UnixMilli(*a.AckedAt).UTC()
	}
	if a.ResolvedAt != nil {
		d.ResolvedAt = time.UnixMilli(*a.ResolvedAt).UTC()
	}
	if a.ResolvedByName != "" {
		d.ResolvedByName = a.ResolvedByName
	} else if a.ResolvedBy == "system" {
		d.ResolvedByName = "System"
	}
	return d
}
