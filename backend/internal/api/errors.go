package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/profile"
	"github.com/CodeByVoid/guildhall/backend/internal/recovery"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Canonical wire error reasons from contracts/errors.md and ADR 0013 (all lower_snake, R1).
// Aliases listed in contracts/errors.md are intentionally excluded and never emitted.
const (
	// unauthenticated
	ReasonTokenExpired   = "token_expired"
	ReasonDeviceRevoked  = "device_revoked"
	ReasonReauthRequired = "reauth_required"

	// permission_denied
	ReasonRole                   = "role"
	ReasonPrivateThread          = "private_thread"
	ReasonRedLine                = "red_line"
	ReasonNotProvisioned         = "not_provisioned"
	ReasonMemberDeactivated      = "member_deactivated"
	ReasonSuperAdminOnly         = "super_admin_only"
	ReasonOwnerOnly              = "owner_only"
	ReasonSelfConfirm            = "self_confirm"
	ReasonSelfGrant              = "self_grant"
	ReasonGrantNotAllowed        = "grant_not_allowed"
	ReasonDesktopRequired        = "desktop_required"
	ReasonReleaseManagerRequired = "release_manager_required"
	ReasonDevinfoPathNotAllowed  = "devinfo_path_not_allowed"

	// invalid_argument
	ReasonWindowInvalid          = "window_invalid"
	ReasonURLInvalid             = "url_invalid"
	ReasonSecretRequired         = "secret_required"
	ReasonTemplateMissingProject = "template_missing_project"

	// already_exists
	ReasonClientMsgID   = "client_msg_id"
	ReasonNodeNameTaken = "node_name_taken"

	// aborted
	ReasonVersionConflict = "version_conflict"

	// failed_precondition
	ReasonThreadBusyForSteer          = "thread_busy_for_steer"
	ReasonLockHeld                    = "lock_held"
	ReasonStaleFencingToken           = "stale_fencing_token"
	ReasonUnrecordedCommit            = "unrecorded_commit"
	ReasonSecretDetected              = "secret_detected"
	ReasonClientTooOld                = "client_too_old"
	ReasonHubRecovering               = "hub_recovering"
	ReasonKillSwitch                  = "kill_switch"
	ReasonTermsCheckMissing           = "terms_check_missing"
	ReasonProfileLimit                = "profile_limit"
	ReasonProfileExceedsHardware      = "profile_exceeds_hardware"
	ReasonNoWindowsBuilder            = "no_windows_builder"
	ReasonNoTrustedWindowsSigner      = "no_trusted_windows_signer"
	ReasonNoWindowsSigningRoute       = "no_windows_signing_route"
	ReasonNoHeavyBuilder              = "no_heavy_builder"
	ReasonHeavyWindow                 = "heavy_window"
	ReasonNodeOffline                 = "node_offline"
	ReasonSigningNotAllowed           = "signing_not_allowed"
	ReasonSigningNotAllowedHere       = "signing_not_allowed_here"
	ReasonDevinfoPinUnverified        = "devinfo_pin_unverified"
	ReasonSignoffRequired             = "signoff_required"
	ReasonDeveloperAccountUnconfirmed = "developer_account_unconfirmed"
	ReasonChannelDisabled             = "channel_disabled"
	ReasonPrivacyAckRequired          = "privacy_ack_required"
	ReasonCrashReportsOff             = "crash_reports_off"
	ReasonOwnerCannotBeDeactivated    = "owner_cannot_be_deactivated"
	ReasonOwnerProtected              = "owner_protected"
	ReasonLastSuperAdmin              = "last_super_admin"
	ReasonTransferTargetInvalid       = "transfer_target_invalid"
	ReasonTransferExpired             = "transfer_expired"
	ReasonOwnershipTransferPending    = "ownership_transfer_pending"
	ReasonTwoPersonPending            = "two_person_pending"
	ReasonRunnerUntested              = "runner_untested"
	ReasonCheckRequired               = "check_required"
	ReasonCheckStale                  = "check_stale"
	ReasonTestRequired                = "test_required"
	ReasonTestRunning                 = "test_running"
	ReasonProviderNotImplemented      = "provider_not_implemented"
	ReasonWallOnHub                   = "wall_on_hub"
	ReasonNoHeavyJobs                 = "no_heavy_jobs"
	ReasonWindowNotNeeded             = "window_not_needed"
	ReasonNoReleaseManager            = "no_release_manager"
	ReasonSecretsLocked               = "secrets_locked"

	// resource_exhausted
	ReasonRateLimit    = "rate_limit"
	ReasonBudgetCap    = "budget_cap"
	ReasonQuota        = "quota"
	ReasonDiskGuard    = "disk_guard"
	ReasonMemoryGuard  = "memory_guard"
	ReasonBodyTooLarge = "body_too_large"
	ReasonQueueFull    = "queue_full"

	// unavailable
	ReasonBackendDown       = "backend_down"
	ReasonHermesStarting    = "hermes_starting"
	ReasonFeishuUnreachable = "feishu_unreachable"
	ReasonStoreBusy         = "store_busy"

	// internal
	ReasonInternal = "internal"
)

// canonicalReasons lists every valid (connect.Code, exact reason) pair from contracts/errors.md.
var canonicalReasons = map[connect.Code]map[string]struct{}{
	connect.CodeUnauthenticated: {
		ReasonTokenExpired:   {},
		ReasonDeviceRevoked:  {},
		ReasonReauthRequired: {},
	},
	connect.CodePermissionDenied: {
		ReasonRole:                   {},
		ReasonPrivateThread:          {},
		ReasonRedLine:                {},
		ReasonNotProvisioned:         {},
		ReasonMemberDeactivated:      {},
		ReasonSuperAdminOnly:         {},
		ReasonOwnerOnly:              {},
		ReasonSelfConfirm:            {},
		ReasonSelfGrant:              {},
		ReasonGrantNotAllowed:        {},
		ReasonDesktopRequired:        {},
		ReasonReleaseManagerRequired: {},
		ReasonDevinfoPathNotAllowed:  {},
	},
	connect.CodeInvalidArgument: {
		"":                           {}, // generic argument validation without sub-reason
		ReasonWindowInvalid:          {},
		ReasonURLInvalid:             {},
		ReasonSecretRequired:         {},
		ReasonTemplateMissingProject: {},
	},
	connect.CodeNotFound: {
		"": {},
	},
	connect.CodeAlreadyExists: {
		"":                  {},
		ReasonClientMsgID:   {},
		ReasonNodeNameTaken: {},
	},
	connect.CodeAborted: {
		ReasonVersionConflict: {},
	},
	connect.CodeFailedPrecondition: {
		ReasonThreadBusyForSteer:          {},
		ReasonLockHeld:                    {},
		ReasonStaleFencingToken:           {},
		ReasonUnrecordedCommit:            {},
		ReasonSecretDetected:              {},
		ReasonClientTooOld:                {},
		ReasonHubRecovering:               {},
		ReasonKillSwitch:                  {},
		ReasonTermsCheckMissing:           {},
		ReasonProfileLimit:                {},
		ReasonProfileExceedsHardware:      {},
		ReasonNoWindowsBuilder:            {},
		ReasonNoTrustedWindowsSigner:      {},
		ReasonNoWindowsSigningRoute:       {},
		ReasonNoHeavyBuilder:              {},
		ReasonHeavyWindow:                 {},
		ReasonNodeOffline:                 {},
		ReasonSigningNotAllowed:           {},
		ReasonSigningNotAllowedHere:       {},
		ReasonDevinfoPinUnverified:        {},
		ReasonSignoffRequired:             {},
		ReasonDeveloperAccountUnconfirmed: {},
		ReasonChannelDisabled:             {},
		ReasonPrivacyAckRequired:          {},
		ReasonCrashReportsOff:             {},
		ReasonOwnerCannotBeDeactivated:    {},
		ReasonOwnerProtected:              {},
		ReasonLastSuperAdmin:              {},
		ReasonTransferTargetInvalid:       {},
		ReasonTransferExpired:             {},
		ReasonOwnershipTransferPending:    {},
		ReasonTwoPersonPending:            {},
		ReasonRunnerUntested:              {},
		ReasonCheckRequired:               {},
		ReasonCheckStale:                  {},
		ReasonTestRequired:                {},
		ReasonTestRunning:                 {},
		ReasonProviderNotImplemented:      {},
		ReasonWallOnHub:                   {},
		ReasonNoHeavyJobs:                 {},
		ReasonWindowNotNeeded:             {},
		ReasonNoReleaseManager:            {},
		ReasonSecretsLocked:               {},
	},
	connect.CodeResourceExhausted: {
		ReasonRateLimit:    {},
		ReasonBudgetCap:    {},
		ReasonQuota:        {},
		ReasonDiskGuard:    {},
		ReasonMemoryGuard:  {},
		ReasonBodyTooLarge: {},
		ReasonQueueFull:    {},
	},
	connect.CodeUnavailable: {
		ReasonBackendDown:       {},
		ReasonHermesStarting:    {},
		ReasonFeishuUnreachable: {},
		ReasonStoreBusy:         {},
	},
	connect.CodeDeadlineExceeded: {
		"": {},
	},
	connect.CodeCanceled: {
		"": {},
	},
	connect.CodeUnimplemented: {
		"": {},
	},
	connect.CodeInternal: {
		"":             {},
		ReasonInternal: {},
	},
}

// IsCanonicalReason reports whether (code, reason) is listed in contracts/errors.md (R1, ADR 0013).
// Non-canonical or alias reasons return false so the error interceptor never leaks unknown reasons.
func IsCanonicalReason(code connect.Code, reason string) bool {
	if allowed, ok := canonicalReasons[code]; ok {
		if _, exact := allowed[reason]; exact {
			return true
		}
	}
	// Parameterized canonical reasons (`policy:<name>` and `setting_invalid:<key>`).
	switch code {
	case connect.CodePermissionDenied:
		if suffix, ok := strings.CutPrefix(reason, "policy:"); ok {
			return validReasonParam(suffix)
		}
	case connect.CodeInvalidArgument:
		if suffix, ok := strings.CutPrefix(reason, "setting_invalid:"); ok {
			return validReasonParam(suffix)
		}
	}
	return false
}

func validReasonParam(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '.' || c == '-' {
			continue
		}
		return false
	}
	return true
}

// WireError may be implemented by domain errors in other internal packages so api maps them cleanly
// without those packages importing internal/api.
type WireError interface {
	error
	WireCode() connect.Code
	WireReason() string
	WireMessage() string
}

// Error is a canonical domain/API error mapped by NormalizeError onto Connect codes and
// guildhall.v1.ErrorDetail.
type Error struct {
	Code              connect.Code
	Reason            string
	Message           string
	RetryAfterMs      int64
	FieldErrors       []*v1.FieldError
	Params            map[string]string
	Link              string
	CurrentEntity     []byte
	CurrentEntityType string
	UpdateURL         string
	Cause             error
}

// NewError creates a canonical API error.
func NewError(code connect.Code, reason, message string) *Error {
	return &Error{
		Code:    code,
		Reason:  reason,
		Message: message,
	}
}

func (e *Error) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("api: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("api: %s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error { return e.Cause }

// WithCause attaches a local-only cause for server-side logging (never sent on the wire).
func (e *Error) WithCause(err error) *Error {
	cp := *e
	cp.Cause = err
	return &cp
}

// WithRetryAfter sets RetryAfterMs from d (clamped to >= 1 ms when d > 0).
func (e *Error) WithRetryAfter(d time.Duration) *Error {
	cp := *e
	if d > 0 {
		ms := d.Milliseconds()
		if ms < 1 {
			ms = 1
		}
		cp.RetryAfterMs = ms
	}
	return &cp
}

// WithParams attaches ICU formatting parameters for the client message catalog.
func (e *Error) WithParams(params map[string]string) *Error {
	cp := *e
	cp.Params = params
	return &cp
}

// WithFieldErrors attaches field-level validation errors.
func (e *Error) WithFieldErrors(errs ...*v1.FieldError) *Error {
	cp := *e
	cp.FieldErrors = errs
	return &cp
}

// WithLink attaches a deep link for the "what you can do" action.
func (e *Error) WithLink(link string) *Error {
	cp := *e
	cp.Link = link
	return &cp
}

// WithCurrentEntity attaches the serialized current entity for aborted/version_conflict.
func (e *Error) WithCurrentEntity(entityType string, raw []byte) *Error {
	cp := *e
	cp.CurrentEntityType = entityType
	cp.CurrentEntity = raw
	return &cp
}

// WithUpdateURL attaches the client update URL for failed_precondition/client_too_old.
func (e *Error) WithUpdateURL(u string) *Error {
	cp := *e
	cp.UpdateURL = u
	return &cp
}

// Canonical convenience error constructors.
func ErrUnauthenticated(reason, msg string) *Error {
	return NewError(connect.CodeUnauthenticated, reason, msg)
}

func ErrPermissionDenied(reason, msg string) *Error {
	return NewError(connect.CodePermissionDenied, reason, msg)
}

func ErrInvalidArgument(reason, msg string) *Error {
	return NewError(connect.CodeInvalidArgument, reason, msg)
}

func ErrNotFound(msg string) *Error {
	return NewError(connect.CodeNotFound, "", msg)
}

func ErrFailedPrecondition(reason, msg string) *Error {
	return NewError(connect.CodeFailedPrecondition, reason, msg)
}

func ErrRateLimited(retryAfter time.Duration) *Error {
	if retryAfter <= 0 {
		retryAfter = time.Second
	}
	return NewError(connect.CodeResourceExhausted, ReasonRateLimit, "rate limit exceeded").
		WithRetryAfter(retryAfter)
}

func ErrBodyTooLarge(maxBytes int64) *Error {
	return NewError(connect.CodeResourceExhausted, ReasonBodyTooLarge,
		fmt.Sprintf("request body exceeds %d byte limit", maxBytes))
}

func ErrHubRecovering(retryAfter time.Duration) *Error {
	if retryAfter <= 0 {
		retryAfter = time.Second
	}
	return NewError(connect.CodeFailedPrecondition, ReasonHubRecovering,
		"hub is recovering after restart").WithRetryAfter(retryAfter)
}

func ErrStoreBusy(retryAfter time.Duration) *Error {
	if retryAfter <= 0 {
		retryAfter = 500 * time.Millisecond
	}
	return NewError(connect.CodeUnavailable, ReasonStoreBusy, "hub store write queue is busy").
		WithRetryAfter(retryAfter)
}

func ErrClientTooOld(updateURL string) *Error {
	return NewError(connect.CodeFailedPrecondition, ReasonClientTooOld,
		"client version is older than the hub minimum").WithUpdateURL(updateURL)
}

func ErrDesktopRequired() *Error {
	return NewError(connect.CodePermissionDenied, ReasonDesktopRequired, "Continue on desktop")
}

func ErrPrivacyAckRequired() *Error {
	return NewError(connect.CodeFailedPrecondition, ReasonPrivacyAckRequired,
		"privacy notice acknowledgement required")
}

func ErrReauthRequired(action string) *Error {
	e := NewError(connect.CodeUnauthenticated, ReasonReauthRequired, "re-authentication required")
	if action != "" {
		e = e.WithParams(map[string]string{"action": action})
	}
	return e
}

// NormalizedErrorMeta summarizes the outcome of NormalizeError for logging, metrics, and headers.
type NormalizedErrorMeta struct {
	Code         connect.Code
	Reason       string
	RetryAfterMs int64
	Internal     bool // true when scrubbed/unmapped/non-canonical (log full original error server-side)
}

// NormalizeError maps any Go error into a Connect error carrying a canonical guildhall.v1.ErrorDetail
// and correlation ID. Unknown errors, remote Connect errors, and non-canonical error reasons are
// NEVER leaked on the wire: they always map to connect.CodeInternal with reason "internal" and
// correlation_id (WP-017, Master Plan C1, contracts/errors.md).
func NormalizeError(err error, corrID string) (*connect.Error, NormalizedErrorMeta) {
	if err == nil {
		return nil, NormalizedErrorMeta{}
	}

	// 1. Direct *api.Error
	var ae *Error
	if errors.As(err, &ae) {
		return fromAPIError(ae, corrID)
	}

	// 2. Domain errors from internal packages
	var ie *identity.Error
	if errors.As(err, &ie) {
		return fromIdentityError(ie, corrID)
	}
	if errors.Is(err, store.ErrBusy) {
		return fromAPIError(ErrStoreBusy(500*time.Millisecond).WithCause(err), corrID)
	}
	if errors.Is(err, recovery.ErrHubRecovering) {
		return fromAPIError(ErrHubRecovering(time.Second).WithCause(err), corrID)
	}
	if errors.Is(err, locks.ErrLockHeld) {
		return fromAPIError(ErrFailedPrecondition(ReasonLockHeld, "branch lock is held by another turn").WithCause(err), corrID)
	}
	if errors.Is(err, locks.ErrStaleFencingToken) {
		return fromAPIError(ErrFailedPrecondition(ReasonStaleFencingToken, "fencing token expired or superseded").WithCause(err), corrID)
	}
	if errors.Is(err, locks.ErrNotFound) {
		return fromAPIError(ErrNotFound("lock not found").WithCause(err), corrID)
	}
	if errors.Is(err, profile.ErrProfileExceedsHardware) {
		return fromAPIError(ErrFailedPrecondition(ReasonProfileExceedsHardware, "hub profile exceeds hardware").WithCause(err), corrID)
	}

	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		return fromAPIError(ErrBodyTooLarge(maxBytesErr.Limit).WithCause(err), corrID)
	}

	// 3. Structural WireError implemented by other internal packages
	var we WireError
	if errors.As(err, &we) {
		return fromAPIError(&Error{
			Code:    we.WireCode(),
			Reason:  we.WireReason(),
			Message: we.WireMessage(),
			Cause:   err,
		}, corrID)
	}

	// 4. Context termination (never leak wrapped internal text)
	if errors.Is(err, context.DeadlineExceeded) {
		return buildConnectError(connect.CodeDeadlineExceeded, &v1.ErrorDetail{
			Message:       "request deadline exceeded",
			CorrelationId: corrID,
		}, err), NormalizedErrorMeta{Code: connect.CodeDeadlineExceeded}
	}
	if errors.Is(err, context.Canceled) {
		return buildConnectError(connect.CodeCanceled, &v1.ErrorDetail{
			Message:       "request canceled",
			CorrelationId: corrID,
		}, err), NormalizedErrorMeta{Code: connect.CodeCanceled}
	}

	// 5. Locally-authored *connect.Error (e.g. from identity.AuthHandler or connecthttp codec)
	var ce *connect.Error
	if errors.As(err, &ce) && !ce.IsRemote() {
		return fromLocalConnectError(ce, corrID)
	}

	// 6. Anything else (unknown Go error, remote Connect error, SQL/OS/fs error): scrub completely.
	return internalConnectError(corrID, err), NormalizedErrorMeta{
		Code:     connect.CodeInternal,
		Reason:   ReasonInternal,
		Internal: true,
	}
}

func fromAPIError(ae *Error, corrID string) (*connect.Error, NormalizedErrorMeta) {
	if ae.Code == connect.CodeInternal || !IsCanonicalReason(ae.Code, ae.Reason) {
		return internalConnectError(corrID, ae), NormalizedErrorMeta{
			Code:     connect.CodeInternal,
			Reason:   ReasonInternal,
			Internal: true,
		}
	}
	det := &v1.ErrorDetail{
		Reason:            ae.Reason,
		Message:           ae.Message,
		CorrelationId:     corrID,
		FieldErrors:       ae.FieldErrors,
		Params:            ae.Params,
		Link:              ae.Link,
		CurrentEntity:     ae.CurrentEntity,
		CurrentEntityType: ae.CurrentEntityType,
		UpdateUrl:         ae.UpdateURL,
	}
	if ae.RetryAfterMs > 0 {
		det.RetryAfterMs = proto.Int64(ae.RetryAfterMs)
	}
	return buildConnectError(ae.Code, det, ae), NormalizedErrorMeta{
		Code:         ae.Code,
		Reason:       ae.Reason,
		RetryAfterMs: ae.RetryAfterMs,
	}
}

func fromIdentityError(ie *identity.Error, corrID string) (*connect.Error, NormalizedErrorMeta) {
	code := connect.CodeInternal
	switch ie.Code {
	case identity.CodeUnauthenticated:
		code = connect.CodeUnauthenticated
	case identity.CodePermissionDenied:
		code = connect.CodePermissionDenied
	case identity.CodeInvalidArgument:
		code = connect.CodeInvalidArgument
	case identity.CodeNotFound:
		code = connect.CodeNotFound
	case identity.CodeAlreadyExists:
		code = connect.CodeAlreadyExists
	case identity.CodeFailedPrecondition:
		code = connect.CodeFailedPrecondition
	case identity.CodeUnavailable:
		code = connect.CodeUnavailable
	}
	return fromAPIError(&Error{
		Code:    code,
		Reason:  ie.Reason,
		Message: ie.Message,
		Params:  ie.Params,
		Cause:   ie,
	}, corrID)
}

func fromLocalConnectError(ce *connect.Error, corrID string) (*connect.Error, NormalizedErrorMeta) {
	code := ce.Code()
	if code == connect.CodeInternal || code == connect.CodeUnknown {
		return internalConnectError(corrID, ce), NormalizedErrorMeta{
			Code:     connect.CodeInternal,
			Reason:   ReasonInternal,
			Internal: true,
		}
	}

	var existing *v1.ErrorDetail
	for _, d := range ce.Details() {
		if msg, err := connectproto.UnmarshalErrorDetail(d); err == nil {
			if ed, ok := msg.(*v1.ErrorDetail); ok {
				existing = proto.Clone(ed).(*v1.ErrorDetail)
				break
			}
		}
	}

	// connecthttp WithReadMaxBytes returns CodeResourceExhausted with no ErrorDetail.
	if existing == nil && code == connect.CodeResourceExhausted {
		low := strings.ToLower(ce.Message())
		if strings.Contains(low, "exceeds") || strings.Contains(low, "limit") || strings.Contains(low, "too large") {
			return fromAPIError(ErrBodyTooLarge(DefaultMaxBodyBytes).WithCause(ce), corrID)
		}
	}

	if existing != nil {
		if !IsCanonicalReason(code, existing.GetReason()) {
			return internalConnectError(corrID, ce), NormalizedErrorMeta{
				Code:     connect.CodeInternal,
				Reason:   ReasonInternal,
				Internal: true,
			}
		}
		if existing.CorrelationId == "" {
			existing.CorrelationId = corrID
		}
		if existing.Message == "" {
			existing.Message = ce.Message()
		}
		return buildConnectError(code, existing, ce), NormalizedErrorMeta{
			Code:         code,
			Reason:       existing.GetReason(),
			RetryAfterMs: existing.GetRetryAfterMs(),
		}
	}

	// Local Connect error with no ErrorDetail (e.g., CodeUnimplemented, CodeInvalidArgument from codec).
	if !IsCanonicalReason(code, "") {
		return internalConnectError(corrID, ce), NormalizedErrorMeta{
			Code:     connect.CodeInternal,
			Reason:   ReasonInternal,
			Internal: true,
		}
	}
	det := &v1.ErrorDetail{
		Message:       ce.Message(),
		CorrelationId: corrID,
	}
	return buildConnectError(code, det, ce), NormalizedErrorMeta{
		Code: code,
	}
}

func internalConnectError(corrID string, cause error) *connect.Error {
	det := &v1.ErrorDetail{
		Reason:        ReasonInternal,
		Message:       "internal error",
		CorrelationId: corrID,
	}
	return buildConnectError(connect.CodeInternal, det, cause)
}

func buildConnectError(code connect.Code, det *v1.ErrorDetail, cause error) *connect.Error {
	msg := det.GetMessage()
	if msg == "" {
		msg = code.String()
	}
	out := connect.NewError(code, msg)
	if cause != nil {
		out = out.WithCause(cause)
	}
	if d, err := connectproto.NewErrorDetail(det); err == nil {
		out = out.WithDetail(d)
	}
	return out
}

// ExtractErrorDetail returns the first guildhall.v1.ErrorDetail attached to a Connect error.
func ExtractErrorDetail(err error) (*v1.ErrorDetail, bool) {
	var ce *connect.Error
	if !errors.As(err, &ce) {
		return nil, false
	}
	for _, d := range ce.Details() {
		if msg, uerr := connectproto.UnmarshalErrorDetail(d); uerr == nil {
			if ed, ok := msg.(*v1.ErrorDetail); ok {
				return ed, true
			}
		}
	}
	return nil, false
}

// RetryAfterSeconds converts milliseconds into an HTTP Retry-After header delta-seconds string
// (ceiling to whole seconds, minimum 1).
func RetryAfterSeconds(ms int64) string {
	if ms <= 0 {
		return "1"
	}
	sec := (ms + 999) / 1000
	if sec < 1 {
		sec = 1
	}
	return strconv.FormatInt(sec, 10)
}
