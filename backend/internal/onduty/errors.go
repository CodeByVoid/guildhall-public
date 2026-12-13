package onduty

import (
	"errors"
	"fmt"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// Canonical wire error reasons from contracts/errors.md (all lower_snake, R1).
const (
	ReasonTokenExpired      = "token_expired"
	ReasonRole              = "role"
	ReasonMemberDeactivated = "member_deactivated"
	ReasonDesktopRequired   = "desktop_required"
	ReasonVersionConflict   = "version_conflict"
)

// Error is a typed domain error carrying a canonical Connect code, lower_snake reason, optional
// field errors, and optional current entity bytes for optimistic concurrency conflicts.
// It structurally implements api.WireError.
type Error struct {
	Code              connect.Code
	Reason            string
	Message           string
	FieldErrors       []*v1.FieldError
	CurrentEntity     []byte
	CurrentEntityType string
	Cause             error
}

func (e *Error) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("onduty: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("onduty: %s: %s", e.Code, e.Message)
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
	ErrRoleDenied        = &Error{Code: connect.CodePermissionDenied, Reason: ReasonRole, Message: "role does not allow this action"}
	ErrMemberDeactivated = &Error{Code: connect.CodePermissionDenied, Reason: ReasonMemberDeactivated, Message: "member is deactivated"}
	ErrDesktopRequired   = &Error{Code: connect.CodePermissionDenied, Reason: ReasonDesktopRequired, Message: "Continue on desktop"}
	ErrInvalidArgument   = &Error{Code: connect.CodeInvalidArgument, Message: "invalid argument"}
	ErrNotFound          = &Error{Code: connect.CodeNotFound, Message: "not found"}
	ErrVersionConflict   = &Error{Code: connect.CodeAborted, Reason: ReasonVersionConflict, Message: "version conflict"}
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

func versionConflictError(current Roster) *Error {
	raw, _ := proto.Marshal(RosterToProto(current))
	return &Error{
		Code:              connect.CodeAborted,
		Reason:            ReasonVersionConflict,
		Message:           fmt.Sprintf("on-duty roster %s expected_version mismatch (current version %d)", current.ID, current.Version),
		CurrentEntity:     raw,
		CurrentEntityType: "guildhall.v1.OnDutyRoster",
	}
}

// ReasonOf returns the canonical wire reason if err wraps an *onduty.Error or *identity.Error.
func ReasonOf(err error) string {
	var oe *Error
	if errors.As(err, &oe) {
		return oe.Reason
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
	var oe *Error
	if errors.As(err, &oe) {
		out := connect.NewError(oe.Code, oe.Message)
		if oe.Cause != nil {
			out = out.WithCause(oe.Cause)
		}
		if oe.Reason != "" || len(oe.FieldErrors) > 0 || len(oe.CurrentEntity) > 0 {
			det := &v1.ErrorDetail{
				Reason:            oe.Reason,
				Message:           oe.Message,
				FieldErrors:       oe.FieldErrors,
				CurrentEntity:     oe.CurrentEntity,
				CurrentEntityType: oe.CurrentEntityType,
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
