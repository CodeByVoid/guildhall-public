package diagnostics

import (
	"errors"
	"fmt"
	"net/http"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
)

// Canonical wire error reasons from contracts/errors.md (all lower_snake, R1).
const (
	ReasonTokenExpired       = "token_expired"
	ReasonDeviceRevoked      = "device_revoked"
	ReasonRole               = "role"
	ReasonDesktopRequired    = "desktop_required"
	ReasonVersionConflict    = "version_conflict"
	ReasonCrashReportsOff    = "crash_reports_off"
	ReasonPrivacyAckRequired = "privacy_ack_required"
	ReasonRateLimit          = "rate_limit"
	ReasonBodyTooLarge       = "body_too_large"
)

// FieldError describes one field-level validation error carried in guildhall.v1.ErrorDetail.
type FieldError struct {
	Field   string
	Reason  string
	Message string
}

// Error is a canonical domain error returned by internal/diagnostics.
// It implements api.WireError structurally so api.NormalizeError preserves its Connect code and reason.
type Error struct {
	Code              connect.Code
	Reason            string
	Message           string
	RetryAfterMs      int64
	FieldErrors       []FieldError
	CurrentEntity     []byte
	CurrentEntityType string
	Cause             error
}

func (e *Error) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("diagnostics: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("diagnostics: %s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error { return e.Cause }

// WireCode implements api.WireError.
func (e *Error) WireCode() connect.Code { return e.Code }

// WireReason implements api.WireError.
func (e *Error) WireReason() string { return e.Reason }

// WireMessage implements api.WireError.
func (e *Error) WireMessage() string { return e.Message }

// Is matches another *Error when Code and Reason agree so callers and tests can use errors.Is.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	if !ok {
		return false
	}
	return e.Code == t.Code && e.Reason == t.Reason
}

// Sentinel domain errors (use with errors.Is).
var (
	ErrUnauthenticated    = &Error{Code: connect.CodeUnauthenticated, Reason: ReasonTokenExpired, Message: "authentication required"}
	ErrDeviceRevoked      = &Error{Code: connect.CodeUnauthenticated, Reason: ReasonDeviceRevoked, Message: "device has been revoked"}
	ErrRoleDenied         = &Error{Code: connect.CodePermissionDenied, Reason: ReasonRole, Message: "role does not allow this diagnostics action"}
	ErrDesktopRequired    = &Error{Code: connect.CodePermissionDenied, Reason: ReasonDesktopRequired, Message: "Continue on desktop"}
	ErrInvalidArgument    = &Error{Code: connect.CodeInvalidArgument, Message: "invalid argument"}
	ErrNotFound           = &Error{Code: connect.CodeNotFound, Message: "diagnostic report not found"}
	ErrVersionConflict    = &Error{Code: connect.CodeAborted, Reason: ReasonVersionConflict, Message: "diagnostics policy version conflict"}
	ErrCrashReportsOff    = &Error{Code: connect.CodeFailedPrecondition, Reason: ReasonCrashReportsOff, Message: "crash reports are turned off"}
	ErrPrivacyAckRequired = &Error{Code: connect.CodeFailedPrecondition, Reason: ReasonPrivacyAckRequired, Message: "privacy notice acknowledgement required"}
	ErrRateLimited        = &Error{Code: connect.CodeResourceExhausted, Reason: ReasonRateLimit, Message: "crash report rate limit exceeded"}
	ErrBodyTooLarge       = &Error{Code: connect.CodeResourceExhausted, Reason: ReasonBodyTooLarge, Message: "crash report payload exceeds 256 KiB limit"}
)

func newError(base *Error, msg string, cause error) *Error {
	if msg == "" {
		msg = base.Message
	}
	return &Error{
		Code:    base.Code,
		Reason:  base.Reason,
		Message: msg,
		Cause:   cause,
	}
}

func newInvalidFieldError(msg string, fields ...FieldError) *Error {
	return &Error{
		Code:        connect.CodeInvalidArgument,
		Message:     msg,
		FieldErrors: fields,
	}
}

func newPolicyVersionConflictError(cur Policy) *Error {
	raw, _ := proto.Marshal(cur.ToProto())
	return &Error{
		Code:              connect.CodeAborted,
		Reason:            ReasonVersionConflict,
		Message:           fmt.Sprintf("diagnostics policy expected_version mismatch (current version %d)", cur.Version),
		CurrentEntity:     raw,
		CurrentEntityType: "guildhall.v1.DiagnosticsPolicy",
	}
}

// ReasonOf returns the canonical wire reason if err wraps a *diagnostics.Error, *settings.Error, or *identity.Error.
func ReasonOf(err error) string {
	var de *Error
	if errors.As(err, &de) {
		return de.Reason
	}
	if r := settings.ReasonOf(err); r != "" {
		return r
	}
	return identity.ReasonOf(err)
}

// ToConnectError converts a diagnostics/settings/identity domain error into a *connect.Error
// carrying a canonical guildhall.v1.ErrorDetail (contracts/errors.md, R1).
func ToConnectError(err error) *connect.Error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	var de *Error
	if errors.As(err, &de) {
		out := connect.NewError(de.Code, de.Message)
		if de.Cause != nil {
			out = out.WithCause(de.Cause)
		}
		if de.Reason != "" || len(de.FieldErrors) > 0 || len(de.CurrentEntity) > 0 || de.RetryAfterMs > 0 {
			protoFields := make([]*v1.FieldError, 0, len(de.FieldErrors))
			for _, fe := range de.FieldErrors {
				protoFields = append(protoFields, &v1.FieldError{
					Field:   fe.Field,
					Reason:  fe.Reason,
					Message: fe.Message,
				})
			}
			det := &v1.ErrorDetail{
				Reason:            de.Reason,
				Message:           de.Message,
				FieldErrors:       protoFields,
				CurrentEntity:     de.CurrentEntity,
				CurrentEntityType: de.CurrentEntityType,
			}
			if de.RetryAfterMs > 0 {
				det.RetryAfterMs = proto.Int64(de.RetryAfterMs)
			}
			if d, derr := connectproto.NewErrorDetail(det); derr == nil {
				out = out.WithDetail(d)
			}
		}
		return out
	}
	var se *settings.Error
	if errors.As(err, &se) {
		return settings.ToConnectError(err)
	}
	var ie *identity.Error
	if errors.As(err, &ie) {
		return identity.ToConnectError(err)
	}
	return connect.NewError(connect.CodeInternal, "internal error").WithCause(err)
}

// httpStatusForError maps a domain error to its canonical HTTP status, wire code, and reason
// for the POST /crash HTTP endpoint.
func httpStatusForError(err error) (status int, code, reason, message string) {
	var de *Error
	if errors.As(err, &de) {
		switch de.Code {
		case connect.CodeUnauthenticated:
			return http.StatusUnauthorized, "unauthenticated", de.Reason, de.Message
		case connect.CodePermissionDenied:
			return http.StatusForbidden, "permission_denied", de.Reason, de.Message
		case connect.CodeInvalidArgument:
			return http.StatusBadRequest, "invalid_argument", de.Reason, de.Message
		case connect.CodeNotFound:
			return http.StatusNotFound, "not_found", de.Reason, de.Message
		case connect.CodeFailedPrecondition:
			return http.StatusPreconditionFailed, "failed_precondition", de.Reason, de.Message
		case connect.CodeResourceExhausted:
			if de.Reason == ReasonBodyTooLarge {
				return http.StatusRequestEntityTooLarge, "invalid_argument", ReasonBodyTooLarge, de.Message
			}
			return http.StatusTooManyRequests, "resource_exhausted", de.Reason, de.Message
		case connect.CodeAborted:
			return http.StatusConflict, "aborted", de.Reason, de.Message
		}
	}
	var ie *identity.Error
	if errors.As(err, &ie) {
		switch ie.Code {
		case identity.CodeUnauthenticated:
			return http.StatusUnauthorized, "unauthenticated", ie.Reason, ie.Message
		case identity.CodePermissionDenied:
			return http.StatusForbidden, "permission_denied", ie.Reason, ie.Message
		}
	}
	return http.StatusInternalServerError, "internal", "internal", "internal error"
}
