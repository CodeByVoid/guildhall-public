package twoperson

import (
	"errors"
	"fmt"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

// ErrorCode is the transport-independent status class matching contracts/errors.md.
type ErrorCode string

const (
	CodePermissionDenied   ErrorCode = "permission_denied"
	CodeInvalidArgument    ErrorCode = "invalid_argument"
	CodeNotFound           ErrorCode = "not_found"
	CodeFailedPrecondition ErrorCode = "failed_precondition"
)

// Canonical wire error reasons from contracts/errors.md and ADR 0013 (all lower_snake, R1).
// Never emit legacy aliases (`two_person_required`, `self_approval`, etc.).
const (
	ReasonSelfConfirm            = "self_confirm"
	ReasonSuperAdminOnly         = "super_admin_only"
	ReasonReleaseManagerRequired = "release_manager_required"
	ReasonOwnerOnly              = "owner_only"
	ReasonRole                   = "role"
	ReasonDesktopRequired        = "desktop_required"
	ReasonMemberDeactivated      = "member_deactivated"
	ReasonTwoPersonPending       = "two_person_pending"
)

// Error is a domain error carrying a canonical wire code and lower_snake reason (contracts/errors.md).
type Error struct {
	Code    ErrorCode
	Reason  string
	Message string
	Params  map[string]string
	Cause   error
}

func (e *Error) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("twoperson: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("twoperson: %s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error { return e.Cause }

// Is matches another *Error when Code and Reason agree.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	if !ok {
		return false
	}
	return e.Code == t.Code && e.Reason == t.Reason
}

// Sentinel errors for callers and tests (use errors.Is).
var (
	ErrSelfConfirm              = &Error{Code: CodePermissionDenied, Reason: ReasonSelfConfirm, Message: "initiator cannot confirm their own two-person action"}
	ErrSuperAdminOnly           = &Error{Code: CodePermissionDenied, Reason: ReasonSuperAdminOnly, Message: "action requires super_admin or the hub owner"}
	ErrReleaseManagerRequired   = &Error{Code: CodePermissionDenied, Reason: ReasonReleaseManagerRequired, Message: "action requires release_manager or the hub owner"}
	ErrOwnerOnly                = &Error{Code: CodePermissionDenied, Reason: ReasonOwnerOnly, Message: "action requires the hub owner"}
	ErrRoleDenied               = &Error{Code: CodePermissionDenied, Reason: ReasonRole, Message: "caller's roles do not allow this two-person action"}
	ErrDesktopRequired          = &Error{Code: CodePermissionDenied, Reason: ReasonDesktopRequired, Message: "two-person approvals require a desktop client"}
	ErrMemberDeactivated        = &Error{Code: CodePermissionDenied, Reason: ReasonMemberDeactivated, Message: "account is not active"}
	ErrTwoPersonPending         = &Error{Code: CodeFailedPrecondition, Reason: ReasonTwoPersonPending, Message: "the same two-person action already waits for confirmation"}
	ErrExpired                  = &Error{Code: CodeFailedPrecondition, Message: "two-person request has expired"}
	ErrNotPending               = &Error{Code: CodeFailedPrecondition, Message: "two-person request is no longer pending"}
	ErrSoloConfirmationRequired = &Error{Code: CodeFailedPrecondition, Message: "solo-mode two-person action requires explicit confirmation"}
	ErrSoloNotAllowed           = &Error{Code: CodeFailedPrecondition, Message: "this two-person action cannot run in solo mode"}
	ErrInvalidArgument          = &Error{Code: CodeInvalidArgument, Message: "invalid argument"}
	ErrNotFound                 = &Error{Code: CodeNotFound, Message: "two-person request not found"}
)

func newError(base *Error, msg string, cause error) *Error {
	return &Error{
		Code:    base.Code,
		Reason:  base.Reason,
		Message: msg,
		Cause:   cause,
	}
}

// ReasonOf returns the canonical wire reason if err wraps a *twoperson.Error.
func ReasonOf(err error) string {
	var te *Error
	if errors.As(err, &te) {
		return te.Reason
	}
	return ""
}

// CodeOf returns the ErrorCode if err wraps a *twoperson.Error.
func CodeOf(err error) ErrorCode {
	var te *Error
	if errors.As(err, &te) {
		return te.Code
	}
	return ""
}

// ToConnectError converts a *twoperson.Error into a *connect.Error carrying a canonical
// guildhall.v1.ErrorDetail (contracts/errors.md, R1, ADR 0013).
func ToConnectError(err error) *connect.Error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	var te *Error
	if !errors.As(err, &te) {
		return connect.NewError(connect.CodeInternal, "internal error").WithCause(err)
	}
	code := connect.CodeInternal
	switch te.Code {
	case CodePermissionDenied:
		code = connect.CodePermissionDenied
	case CodeInvalidArgument:
		code = connect.CodeInvalidArgument
	case CodeNotFound:
		code = connect.CodeNotFound
	case CodeFailedPrecondition:
		code = connect.CodeFailedPrecondition
	}
	out := connect.NewError(code, te.Message).WithCause(err)
	if te.Reason != "" {
		if det, derr := connectproto.NewErrorDetail(&v1.ErrorDetail{
			Reason:  te.Reason,
			Message: te.Message,
			Params:  te.Params,
		}); derr == nil {
			out = out.WithDetail(det)
		}
	}
	return out
}
