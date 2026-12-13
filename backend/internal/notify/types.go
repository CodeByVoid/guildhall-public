package notify

import (
	"fmt"
	"strings"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

// PushProvider identifies the mobile push transport for a registered device token.
type PushProvider string

const (
	ProviderAPNs        PushProvider = "apns"
	ProviderAPNsSandbox PushProvider = "apns_sandbox"
	ProviderFCM         PushProvider = "fcm"
)

// Valid reports whether p is a supported push provider.
func (p PushProvider) Valid() bool {
	switch p {
	case ProviderAPNs, ProviderAPNsSandbox, ProviderFCM:
		return true
	default:
		return false
	}
}

// IsAPNs reports whether p targets Apple Push Notification service (production or sandbox).
func (p PushProvider) IsAPNs() bool {
	return p == ProviderAPNs || p == ProviderAPNsSandbox
}

// ProviderFromProto maps guildhall.v1.PushProvider and optional environment to PushProvider.
func ProviderFromProto(p v1.PushProvider, env string) (PushProvider, string, error) {
	normEnv := strings.ToLower(strings.TrimSpace(env))
	switch p {
	case v1.PushProvider_PUSH_PROVIDER_APNS:
		if normEnv == EnvSandbox {
			return ProviderAPNsSandbox, EnvSandbox, nil
		}
		if normEnv == "" || normEnv == EnvProduction {
			return ProviderAPNs, EnvProduction, nil
		}
		return "", "", wrapWire(ErrInvalidArgument, fmt.Sprintf("invalid APNs environment %q", env), nil)
	case v1.PushProvider_PUSH_PROVIDER_APNS_SANDBOX:
		return ProviderAPNsSandbox, EnvSandbox, nil
	case v1.PushProvider_PUSH_PROVIDER_FCM:
		if normEnv == "" {
			normEnv = EnvProduction
		}
		if normEnv != EnvProduction && normEnv != EnvSandbox {
			return "", "", wrapWire(ErrInvalidArgument, fmt.Sprintf("invalid FCM environment %q", env), nil)
		}
		return ProviderFCM, normEnv, nil
	default:
		return "", "", wrapWire(ErrInvalidArgument, fmt.Sprintf("unsupported push provider %v", p), nil)
	}
}

// Push delivery environments.
const (
	EnvProduction = "production"
	EnvSandbox    = "sandbox"
)

// EventKind identifies the notification event type (Dev Plan §7.7, §9.7, §10.7, notification.proto).
type EventKind string

const (
	EventTag             EventKind = "tag"
	EventMention         EventKind = "mention"
	EventNeedsInput      EventKind = "needs_input"
	EventApprovalChanged EventKind = "approval_changed"
	EventHandover        EventKind = "handover"
	EventBuildFinished   EventKind = "build_finished"
	EventBuildFailed     EventKind = "build_failed"
	EventInterrupted     EventKind = "interrupted"
	EventAlertRouted     EventKind = "alert_routed"
)

// Priority classifies urgency for P15 focus hold bypass and mobile interruption levels.
type Priority string

const (
	PriorityNormal   Priority = "normal"
	PriorityHigh     Priority = "high"
	PriorityCritical Priority = "critical" // P0 / critical on-duty alert: bypasses P15 focus hold
)

// IsCritical reports whether pri bypasses P15 focus hold (Dev Plan §7.7).
func (p Priority) IsCritical() bool {
	return strings.EqualFold(string(p), string(PriorityCritical)) || strings.EqualFold(string(p), "p0")
}

// D2 Private-thread generic lock-screen strings (Master Plan D2, R22).
// Push notifications for private threads NEVER include message text, excerpts, or thread titles.
const (
	PrivateTitleEN     = "New private message"
	PrivateTitleZhHans = "新私有消息"
)

// DefaultNativeScheme is the registered Guild Hall URL scheme (Dev Plan §9.7, §10.7).
const DefaultNativeScheme = "guildhall"

// DeviceToken represents one active device push registration read from SQLite `device`.
type DeviceToken struct {
	DeviceID    string
	MemberID    string
	Platform    string
	Provider    PushProvider
	Environment string
	Token       string
	Locale      string
}

// RegisterTokenInput registers or replaces a device's push token.
type RegisterTokenInput struct {
	MemberID    string
	DeviceID    string
	Provider    PushProvider
	Environment string
	Token       string
}

// NotificationEvent is a domain event routed through notify.Service.
type NotificationEvent struct {
	MemberID         string
	Kind             EventKind
	Priority         Priority
	TitleEN          string
	TitleZhHans      string
	BodyEN           string
	BodyZhHans       string
	ThreadID         string
	ThreadVisibility string // "shared" | "private"
	ThreadCreatorID  string
	Private          bool
	Seq              int64
	AlertID          string
	AlertKind        string
	AlertSeverity    string
	EscalationLevel  int32
	BuildJobID       string
	HandoverID       string
	Ref              string
	CollapseID       string
}

// PushPayload is the normalized, privacy-safe notification payload delivered to APNs or FCM.
type PushPayload struct {
	NotificationID    string
	Kind              EventKind
	Title             string
	Subtitle          string
	Body              string
	DeepLink          string
	ThreadID          string
	Seq               int64
	AlertID           string
	AlertKind         string
	Severity          string
	EscalationLevel   int32
	Private           bool
	Critical          bool
	CollapseID        string
	InterruptionLevel string // "active" | "time-sensitive" | "critical"
	AndroidChannelID  string // "guildhall_messages" | "guildhall_alerts"
}

// DeliveryOutcome records the result of sending to one registered device.
type DeliveryOutcome struct {
	DeviceID    string
	Provider    PushProvider
	Environment string
	Delivered   bool
	PurgedStale bool
	Error       string
}

// DispatchReport summarizes one NotifyEvent or SendPush call.
type DispatchReport struct {
	NotificationID  string
	MemberID        string
	DeepLink        string
	Held            bool
	HeldUntil       int64
	SkippedInfo     bool
	PrivateRedacted bool
	Attempted       int
	Delivered       int
	PurgedTokens    int
	Outcomes        []DeliveryOutcome
}

// ThreadDeepLink constructs `guildhall://thread/<id>?seq=<n>` (or without seq when seq <= 0).
func ThreadDeepLink(scheme, threadID string, seq int64) string {
	s := normalizeScheme(scheme)
	id := strings.TrimSpace(threadID)
	if id == "" {
		return s + "://home"
	}
	if seq > 0 {
		return fmt.Sprintf("%s://thread/%s?seq=%d", s, id, seq)
	}
	return fmt.Sprintf("%s://thread/%s", s, id)
}

// AlertDeepLink constructs `guildhall://alert/<id>` opening P18 › Health and alerts at that alert.
func AlertDeepLink(scheme, alertID string) string {
	s := normalizeScheme(scheme)
	id := strings.TrimSpace(alertID)
	if id == "" {
		return s + "://admin/alerts"
	}
	return fmt.Sprintf("%s://alert/%s", s, id)
}

// BuildDeepLink constructs `guildhall://build/<id>`.
func BuildDeepLink(scheme, jobID string) string {
	s := normalizeScheme(scheme)
	id := strings.TrimSpace(jobID)
	if id == "" {
		return s + "://builds"
	}
	return fmt.Sprintf("%s://build/%s", s, id)
}

// HandoverDeepLink constructs `guildhall://handover/<id>`.
func HandoverDeepLink(scheme, handoverID string) string {
	s := normalizeScheme(scheme)
	id := strings.TrimSpace(handoverID)
	if id == "" {
		return s + "://admin/handovers"
	}
	return fmt.Sprintf("%s://handover/%s", s, id)
}

func normalizeScheme(scheme string) string {
	s := strings.TrimSpace(strings.TrimSuffix(scheme, "://"))
	if s == "" {
		return DefaultNativeScheme
	}
	return s
}

func normalizeLocale(lang string) string {
	l := strings.ToLower(strings.TrimSpace(lang))
	if l == "en" || strings.HasPrefix(l, "en-") || strings.HasPrefix(l, "en_") {
		return "en"
	}
	return "zh-Hans"
}
