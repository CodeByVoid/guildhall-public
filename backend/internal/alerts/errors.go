package alerts

import (
	"errors"
	"fmt"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// Canonical wire error reasons from contracts/errors.md (all lower_snake, R1).
const (
	ReasonTokenExpired      = "token_expired"
	ReasonReauthRequired    = "reauth_required"
	ReasonRole              = "role"
	ReasonMemberDeactivated = "member_deactivated"
	ReasonDesktopRequired   = "desktop_required"
)

// Error is a typed domain error carrying a canonical Connect code and lower_snake reason.
// It structurally implements api.WireError.
type Error struct {
	Code        connect.Code
	Reason      string
	Message     string
	FieldErrors []*v1.FieldError
	Cause       error
}

func (e *Error) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("alerts: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("alerts: %s: %s", e.Code, e.Message)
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

// Sentinel errors for callers and tests (use errors.Is).
var (
	ErrUnauthenticated   = &Error{Code: connect.CodeUnauthenticated, Reason: ReasonTokenExpired, Message: "authentication required"}
	ErrReauthRequired    = &Error{Code: connect.CodeUnauthenticated, Reason: ReasonReauthRequired, Message: "re-authentication required"}
	ErrRoleDenied        = &Error{Code: connect.CodePermissionDenied, Reason: ReasonRole, Message: "role does not allow this action"}
	ErrMemberDeactivated = &Error{Code: connect.CodePermissionDenied, Reason: ReasonMemberDeactivated, Message: "member is deactivated"}
	ErrDesktopRequired   = &Error{Code: connect.CodePermissionDenied, Reason: ReasonDesktopRequired, Message: "Continue on desktop"}
	ErrInvalidArgument   = &Error{Code: connect.CodeInvalidArgument, Message: "invalid argument"}
	ErrNotFound          = &Error{Code: connect.CodeNotFound, Message: "alert not found"}
	ErrAlreadyResolved   = &Error{Code: connect.CodeFailedPrecondition, Message: "alert is already resolved"}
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

func fieldError(field, reason, msg string) *Error {
	return &Error{
		Code:    connect.CodeInvalidArgument,
		Message: msg,
		FieldErrors: []*v1.FieldError{
			{
				Field:   field,
				Reason:  reason,
				Message: msg,
			},
		},
	}
}

// ReasonOf returns the canonical wire reason if err wraps an *alerts.Error or *identity.Error.
func ReasonOf(err error) string {
	var ae *Error
	if errors.As(err, &ae) {
		return ae.Reason
	}
	return identity.ReasonOf(err)
}

// ToConnectError converts a domain error into a *connect.Error carrying a guildhall.v1.ErrorDetail.
func ToConnectError(err error) *connect.Error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	var ae *Error
	if errors.As(err, &ae) {
		out := connect.NewError(ae.Code, ae.Message)
		if ae.Cause != nil {
			out = out.WithCause(ae.Cause)
		}
		if ae.Reason != "" || len(ae.FieldErrors) > 0 {
			det := &v1.ErrorDetail{
				Reason:      ae.Reason,
				Message:     ae.Message,
				FieldErrors: ae.FieldErrors,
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
