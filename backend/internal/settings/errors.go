package settings

import (
	"errors"
	"fmt"
	"strings"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// Canonical wire error reasons from contracts/errors.md (all lower_snake, R1).
const (
	ReasonTokenExpired                = "token_expired"
	ReasonRole                        = "role"
	ReasonSuperAdminOnly              = "super_admin_only"
	ReasonReleaseManagerRequired      = "release_manager_required"
	ReasonDesktopRequired             = "desktop_required"
	ReasonWindowInvalid               = "window_invalid"
	ReasonVersionConflict             = "version_conflict"
	ReasonProviderNotImplemented      = "provider_not_implemented"
	ReasonDeveloperAccountUnconfirmed = "developer_account_unconfirmed"
)

// FieldError describes one field-level validation failure carried in guildhall.v1.ErrorDetail.
type FieldError struct {
	Field   string
	Reason  string
	Message string
}

// Error is a canonical domain error returned by internal/settings.
// It implements api.WireError structurally and maps cleanly via ToConnectError.
type Error struct {
	Code              connect.Code
	Reason            string
	Message           string
	FieldErrors       []FieldError
	Params            map[string]string
	Link              string
	CurrentEntity     []byte
	CurrentEntityType string
	Cause             error
}

func (e *Error) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("settings: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("settings: %s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error { return e.Cause }

// WireCode implements api.WireError.
func (e *Error) WireCode() connect.Code { return e.Code }

// WireReason implements api.WireError.
func (e *Error) WireReason() string { return e.Reason }

// WireMessage implements api.WireError.
func (e *Error) WireMessage() string { return e.Message }

// Is matches another *Error when Code and Reason agree so callers/tests can use errors.Is.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	if !ok {
		return false
	}
	return e.Code == t.Code && e.Reason == t.Reason
}

// Sentinel errors for callers and tests.
var (
	ErrUnauthenticated             = &Error{Code: connect.CodeUnauthenticated, Reason: ReasonTokenExpired, Message: "authentication required"}
	ErrRoleDenied                  = &Error{Code: connect.CodePermissionDenied, Reason: ReasonRole, Message: "role does not allow editing this setting"}
	ErrSuperAdminOnly              = &Error{Code: connect.CodePermissionDenied, Reason: ReasonSuperAdminOnly, Message: "action requires super_admin"}
	ErrDesktopRequired             = &Error{Code: connect.CodePermissionDenied, Reason: ReasonDesktopRequired, Message: "Continue on desktop"}
	ErrWindowInvalid               = &Error{Code: connect.CodeInvalidArgument, Reason: ReasonWindowInvalid, Message: "exclusive window setting is invalid"}
	ErrVersionConflict             = &Error{Code: connect.CodeAborted, Reason: ReasonVersionConflict, Message: "setting version conflict"}
	ErrProviderNotImplemented      = &Error{Code: connect.CodeFailedPrecondition, Reason: ReasonProviderNotImplemented, Message: "Windows signing provider external is not implemented in v6"}
	ErrDeveloperAccountUnconfirmed = &Error{Code: connect.CodeFailedPrecondition, Reason: ReasonDeveloperAccountUnconfirmed, Message: "Google Play developer account must be confirmed before enabling Play internal testing"}
	ErrInvalidArgument             = &Error{Code: connect.CodeInvalidArgument, Message: "invalid argument"}
	ErrNotFound                    = &Error{Code: connect.CodeNotFound, Message: "setting not found"}
	ErrUnknownKey                  = &Error{Code: connect.CodeInvalidArgument, Message: "unknown setting key"}
)

func settingInvalidReason(key string) string {
	k := strings.TrimSpace(key)
	if k == "" || len(k) > 128 {
		return ""
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '.' || c == '-' {
			continue
		}
		return ""
	}
	return "setting_invalid:" + k
}

func newSettingInvalidError(key, msg string, fields ...FieldError) *Error {
	return &Error{
		Code:        connect.CodeInvalidArgument,
		Reason:      settingInvalidReason(key),
		Message:     msg,
		FieldErrors: fields,
	}
}

func newWindowInvalidError(msg string, fields ...FieldError) *Error {
	return &Error{
		Code:        connect.CodeInvalidArgument,
		Reason:      ReasonWindowInvalid,
		Message:     msg,
		FieldErrors: fields,
	}
}

func versionConflictError(cur Entry) *Error {
	raw, _ := proto.Marshal(cur.ToProto())
	return &Error{
		Code:              connect.CodeAborted,
		Reason:            ReasonVersionConflict,
		Message:           fmt.Sprintf("setting %s expected_version mismatch (current version %d)", cur.Key, cur.Version),
		CurrentEntity:     raw,
		CurrentEntityType: "guildhall.v1.Setting",
	}
}

// ReasonOf returns the canonical wire reason if err wraps a *settings.Error or *identity.Error.
func ReasonOf(err error) string {
	var se *Error
	if errors.As(err, &se) {
		return se.Reason
	}
	return identity.ReasonOf(err)
}

// FieldErrorsOf extracts field errors from err when it wraps a *settings.Error.
func FieldErrorsOf(err error) []FieldError {
	var se *Error
	if errors.As(err, &se) {
		return append([]FieldError(nil), se.FieldErrors...)
	}
	return nil
}

// ToConnectError converts a domain error (*Error or *identity.Error) into a *connect.Error
// carrying a guildhall.v1.ErrorDetail with canonical lower_snake reason, field errors, and
// current entity payload (contracts/errors.md, R1).
func ToConnectError(err error) *connect.Error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	var se *Error
	if errors.As(err, &se) {
		out := connect.NewError(se.Code, se.Message)
		if se.Cause != nil {
			out = out.WithCause(se.Cause)
		}
		if se.Reason != "" || len(se.FieldErrors) > 0 || len(se.CurrentEntity) > 0 || len(se.Params) > 0 || se.Link != "" {
			protoFields := make([]*v1.FieldError, 0, len(se.FieldErrors))
			for _, fe := range se.FieldErrors {
				protoFields = append(protoFields, &v1.FieldError{
					Field:   fe.Field,
					Reason:  fe.Reason,
					Message: fe.Message,
				})
			}
			det := &v1.ErrorDetail{
				Reason:            se.Reason,
				Message:           se.Message,
				FieldErrors:       protoFields,
				Params:            se.Params,
				Link:              se.Link,
				CurrentEntity:     se.CurrentEntity,
				CurrentEntityType: se.CurrentEntityType,
			}
			if d, derr := connectproto.NewErrorDetail(det); derr == nil {
				out = out.WithDetail(d)
			}
		}
		return out
	}
	var ie *identity.Error
	if errors.As(err, &ie) {
		return identity.ToConnectError(err)
	}
	return connect.NewError(connect.CodeInternal, "internal error").WithCause(err)
}
