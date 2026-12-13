package diagnostics

import (
	"fmt"
	"strings"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// Fixed limits and defaults per WP-186, Dev Plan §3.4/§3.13/§3.14, Master Plan R39 & Part 23·A15, and ADR 0280.
const (
	// MaxCrashBodyBytes is the hard upper bound on incoming crash report payloads (256 KiB).
	MaxCrashBodyBytes int64 = 256 * 1024

	// MaxStackFramesHashed is the number of normalized top frames hashed into stack_hash.
	MaxStackFramesHashed = 10

	// DefaultSpikeCountThreshold triggers client_error_spike when one stack_hash arrives >= 20 times in 1h.
	DefaultSpikeCountThreshold = 20

	// DefaultSpikeMemberThreshold triggers client_error_spike when one stack_hash arrives from > 3 distinct members in 1h.
	DefaultSpikeMemberThreshold = 3

	// DefaultSpikeWindow is the rolling lookback window for spike detection (1 hour).
	DefaultSpikeWindow = time.Hour

	// DefaultSpikeDedupeWindow suppresses duplicate client_error_spike raises for the same stack_hash.
	DefaultSpikeDedupeWindow = time.Hour

	// DefaultPageSize is the default page size for ListMyDiagnostics and ListClientErrors (Master Plan C27).
	DefaultPageSize = 50

	// MaxPageSize caps caller-supplied page sizes.
	MaxPageSize = 200

	// AlertKindClientErrorSpike is the canonical §3.14 alert kind raised on crash spikes.
	AlertKindClientErrorSpike = "client_error_spike"

	// AlertTitleKeyClientErrorSpike is the canonical i18n title key (feishu/i18n.go).
	AlertTitleKeyClientErrorSpike = "alert.kind.client_error_spike"

	// AlertSourceDiagnostics is the source component recorded on spike alerts.
	AlertSourceDiagnostics = "diagnostics"

	// AlertSeverityWarning is the canonical §3.14 severity for client_error_spike.
	AlertSeverityWarning = "warning"

	// MaxMetadataFieldLen bounds structured metadata fields (app_version, build, os_version, device_class, error_code).
	MaxMetadataFieldLen = 256

	// MaxNoteLen bounds the optional note on manual SubmitDiagnostics requests.
	MaxNoteLen = 2048
)

// Client error kind values matching SQLite `client_error.kind` CHECK constraint (0003_v6.sql).
const (
	KindCrash          = "crash"
	KindHang           = "hang"
	KindUnhandledError = "unhandled_error"
)

// Allowed platform values matching SQLite `client_error.platform` CHECK constraint (0003_v6.sql).
const (
	PlatformMacOS   = "macos"
	PlatformWindows = "windows"
	PlatformIOS     = "ios"
	PlatformIPadOS  = "ipados"
	PlatformAndroid = "android"
	PlatformH5      = "h5"
	PlatformTVOS    = "tvos"
)

// ValidPlatform reports whether p is an allowed `client_error.platform` value.
func ValidPlatform(p string) bool {
	switch p {
	case PlatformMacOS, PlatformWindows, PlatformIOS, PlatformIPadOS,
		PlatformAndroid, PlatformH5, PlatformTVOS:
		return true
	default:
		return false
	}
}

// NormalizePlatform trims and lowercases p and validates it against the allowed client platforms.
func NormalizePlatform(p string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(p))
	if !ValidPlatform(norm) {
		return "", newInvalidFieldError(
			fmt.Sprintf("unsupported platform %q", p),
			FieldError{
				Field:   "platform",
				Reason:  "invalid_platform",
				Message: "platform must be one of macos, windows, ios, ipados, android, h5, tvos",
			},
		)
	}
	return norm, nil
}

// PlatformFromProto converts guildhall.v1.ClientKind into a canonical `client_error.platform` string.
func PlatformFromProto(k v1.ClientKind) (string, error) {
	switch k {
	case v1.ClientKind_CLIENT_KIND_MACOS:
		return PlatformMacOS, nil
	case v1.ClientKind_CLIENT_KIND_WINDOWS:
		return PlatformWindows, nil
	case v1.ClientKind_CLIENT_KIND_IOS:
		return PlatformIOS, nil
	case v1.ClientKind_CLIENT_KIND_IPADOS:
		return PlatformIPadOS, nil
	case v1.ClientKind_CLIENT_KIND_ANDROID:
		return PlatformAndroid, nil
	case v1.ClientKind_CLIENT_KIND_H5:
		return PlatformH5, nil
	case v1.ClientKind_CLIENT_KIND_TVOS:
		return PlatformTVOS, nil
	default:
		return "", newInvalidFieldError(
			fmt.Sprintf("unsupported client platform %v", k),
			FieldError{
				Field:   "platform",
				Reason:  "invalid_platform",
				Message: "platform must be one of macos, windows, ios, ipados, android, h5, tvos",
			},
		)
	}
}

// PlatformToProto converts a canonical `client_error.platform` string to guildhall.v1.ClientKind.
func PlatformToProto(p string) v1.ClientKind {
	return identity.ClientKindToProto(identity.ClientKind(p))
}

// ValidKind reports whether k is an allowed `client_error.kind` value.
func ValidKind(k string) bool {
	switch k {
	case KindCrash, KindHang, KindUnhandledError:
		return true
	default:
		return false
	}
}

// NormalizeKind trims and lowercases k; empty defaults to KindCrash.
func NormalizeKind(k string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(k))
	if norm == "" {
		return KindCrash, nil
	}
	if !ValidKind(norm) {
		return "", newInvalidFieldError(
			fmt.Sprintf("unsupported error kind %q", k),
			FieldError{
				Field:   "kind",
				Reason:  "invalid_kind",
				Message: "kind must be one of crash, hang, unhandled_error",
			},
		)
	}
	return norm, nil
}

// KindFromProto converts guildhall.v1.ClientErrorKind to a canonical `client_error.kind` string.
// Unspecified defaults to KindCrash when defaultCrash is true.
func KindFromProto(k v1.ClientErrorKind, defaultCrash bool) (string, error) {
	switch k {
	case v1.ClientErrorKind_CLIENT_ERROR_KIND_UNSPECIFIED:
		if defaultCrash {
			return KindCrash, nil
		}
		return "", nil
	case v1.ClientErrorKind_CLIENT_ERROR_KIND_CRASH:
		return KindCrash, nil
	case v1.ClientErrorKind_CLIENT_ERROR_KIND_HANG:
		return KindHang, nil
	case v1.ClientErrorKind_CLIENT_ERROR_KIND_UNHANDLED_ERROR:
		return KindUnhandledError, nil
	default:
		return "", newInvalidFieldError(
			fmt.Sprintf("unsupported client error kind %v", k),
			FieldError{
				Field:   "kind",
				Reason:  "invalid_kind",
				Message: "kind must be crash, hang, or unhandled_error",
			},
		)
	}
}

// KindToProto converts a canonical `client_error.kind` string to guildhall.v1.ClientErrorKind.
func KindToProto(k string) v1.ClientErrorKind {
	switch k {
	case KindCrash:
		return v1.ClientErrorKind_CLIENT_ERROR_KIND_CRASH
	case KindHang:
		return v1.ClientErrorKind_CLIENT_ERROR_KIND_HANG
	case KindUnhandledError:
		return v1.ClientErrorKind_CLIENT_ERROR_KIND_UNHANDLED_ERROR
	default:
		return v1.ClientErrorKind_CLIENT_ERROR_KIND_UNSPECIFIED
	}
}

// Policy represents the hub-wide crash reporting policy backed by internal/settings.
type Policy struct {
	CrashReportsEnabled bool
	RetentionDays       int32
	Version             int64
}

// ToProto converts Policy to *guildhallv1.DiagnosticsPolicy.
func (p Policy) ToProto() *v1.DiagnosticsPolicy {
	return &v1.DiagnosticsPolicy{
		CrashReportsEnabled: p.CrashReportsEnabled,
		RetentionDays:       p.RetentionDays,
		Version:             p.Version,
	}
}

// SetPolicyInput specifies an AdminService.SetDiagnosticsPolicy update.
type SetPolicyInput struct {
	ActorID             string
	ClientKind          identity.ClientKind
	CrashReportsEnabled bool
	RetentionDays       int32
	ExpectedVersion     int64
}

// MyCrashReportingState reports both the member switch and the admin master switch.
type MyCrashReportingState struct {
	Enabled      bool
	AdminEnabled bool
	Effective    bool
}

// ClientError represents one stored row in SQLite table `client_error`.
type ClientError struct {
	ID           string `json:"id"`
	MemberID     string `json:"member_id"`
	Platform     string `json:"platform"`
	AppVersion   string `json:"app_version"`
	Build        string `json:"build"`
	OSVersion    string `json:"os_version,omitempty"`
	DeviceClass  string `json:"device_class,omitempty"`
	Kind         string `json:"kind"`
	ErrorCode    string `json:"error_code,omitempty"`
	StackHash    string `json:"stack_hash"`
	Stack        string `json:"stack"`
	Symbolicated bool   `json:"symbolicated"`
	CreatedAt    int64  `json:"created_at"`
}

// ToProto converts ClientError to *guildhallv1.ClientError.
func (e ClientError) ToProto() *v1.ClientError {
	return &v1.ClientError{
		Id:           e.ID,
		MemberId:     e.MemberID,
		Platform:     PlatformToProto(e.Platform),
		AppVersion:   e.AppVersion,
		Build:        e.Build,
		OsVersion:    e.OSVersion,
		DeviceClass:  e.DeviceClass,
		Kind:         KindToProto(e.Kind),
		ErrorCode:    e.ErrorCode,
		StackHash:    e.StackHash,
		Stack:        e.Stack,
		Symbolicated: e.Symbolicated,
		CreatedAt:    e.CreatedAt,
	}
}

// ClientErrorGroup summarizes matching `client_error` rows grouped by `stack_hash`.
type ClientErrorGroup struct {
	StackHash   string
	Count       int32
	FirstSeen   int64
	LastSeen    int64
	Platforms   []string
	AppVersions []string
	Sample      ClientError
	MemberCount int32
}

// ToProto converts ClientErrorGroup to *guildhallv1.ClientErrorGroup.
func (g ClientErrorGroup) ToProto() *v1.ClientErrorGroup {
	plats := make([]v1.ClientKind, 0, len(g.Platforms))
	for _, p := range g.Platforms {
		plats = append(plats, PlatformToProto(p))
	}
	return &v1.ClientErrorGroup{
		StackHash:   g.StackHash,
		Count:       g.Count,
		FirstSeen:   g.FirstSeen,
		LastSeen:    g.LastSeen,
		Platforms:   plats,
		AppVersions: append([]string(nil), g.AppVersions...),
		Sample:      g.Sample.ToProto(),
		MemberCount: g.MemberCount,
	}
}

// CrashReportInput is the strictly allowlisted input for SubmitCrashReport and POST /crash.
type CrashReportInput struct {
	MemberID    string
	DeviceID    string
	Platform    string
	AppVersion  string
	Build       string
	OSVersion   string
	DeviceClass string
	Kind        string
	ErrorCode   string
	Stack       string
	OccurredAt  int64  // Unix ms UTC; 0 defaults to now()
	PayloadBlob string // optional sha256 uploaded via PUT /blob
}

// DiagnosticsBundleInput is the input for DiagnosticsService.SubmitDiagnostics.
type DiagnosticsBundleInput struct {
	MemberID   string
	DeviceID   string
	Blob       string
	Platform   string
	AppVersion string
	Note       string
}

// ListClientErrorsFilter filters AdminService.ListClientErrors.
type ListClientErrorsFilter struct {
	ActorID    string
	Platform   string
	AppVersion string
	Since      *int64
	StackHash  string
	MemberID   string
	Kind       string
	PageToken  string
	PageSize   int
}

// ListClientErrorsResult holds both grouped summaries and matching rows for AdminService.ListClientErrors.
type ListClientErrorsResult struct {
	Groups        []ClientErrorGroup
	Rows          []ClientError
	NextPageToken string
}

// ListMyDiagnosticsResult holds the caller's own `client_error` rows for MeService.ListMyDiagnostics.
type ListMyDiagnosticsResult struct {
	Reports       []ClientError
	RetentionDays int32
	NextPageToken string
}

// PruneResult summarizes one execution of PruneExpired.
type PruneResult struct {
	Deleted       int64
	CutoffMs      int64
	RetentionDays int
}
