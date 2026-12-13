package preview

import (
	"errors"
	"fmt"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

// Canonical wire error reasons (contracts/errors.md, R1, all lower_snake).
const (
	ReasonTokenExpired       = "token_expired"
	ReasonPrivateThread      = "private_thread"
	ReasonRole               = "role"
	ReasonPreviewExpired     = "preview_expired"
	ReasonInvalidPath        = "invalid_path"
	ReasonHubRecovering      = "hub_recovering"
	ReasonPrivacyAckRequired = "privacy_ack_required"
)

// Error is a domain error carrying a canonical Connect code and lower_snake wire reason.
type Error struct {
	Code    connect.Code
	Reason  string
	Message string
	Params  map[string]string
	Cause   error
}

func (e *Error) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("preview: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("preview: %s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error          { return e.Cause }
func (e *Error) WireCode() connect.Code { return e.Code }
func (e *Error) WireReason() string     { return e.Reason }
func (e *Error) WireMessage() string    { return e.Message }

// Is compares Code and Reason so errors.Is works cleanly against sentinel errors.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	if !ok {
		return false
	}
	return e.Code == t.Code && e.Reason == t.Reason
}

// Sentinel domain errors.
var (
	ErrUnauthenticated = &Error{Code: connect.CodeUnauthenticated, Reason: ReasonTokenExpired, Message: "authentication required"}
	ErrPrivateThread   = &Error{Code: connect.CodePermissionDenied, Reason: ReasonPrivateThread, Message: "private thread preview is creator-only"}
	ErrAccessDenied    = &Error{Code: connect.CodePermissionDenied, Reason: ReasonRole, Message: "access denied"}
	ErrInvalidArgument = &Error{Code: connect.CodeInvalidArgument, Message: "invalid argument"}
	ErrInvalidPath     = &Error{Code: connect.CodeInvalidArgument, Reason: ReasonInvalidPath, Message: "invalid preview path"}
	ErrNotFound        = &Error{Code: connect.CodeNotFound, Message: "preview not found"}
	ErrExpired         = &Error{Code: connect.CodeFailedPrecondition, Reason: ReasonPreviewExpired, Message: "preview has expired"}
)

func newError(base *Error, msg string, cause error) *Error {
	return &Error{
		Code:    base.Code,
		Reason:  base.Reason,
		Message: msg,
		Cause:   cause,
	}
}

// ToConnectError converts a preview domain error into a *connect.Error carrying a canonical
// guildhall.v1.ErrorDetail (contracts/errors.md, R1).
func ToConnectError(err error) error {
	if err == nil {
		return nil
	}
	if ce, ok := errors.AsType[*connect.Error](err); ok {
		return ce
	}
	pe, ok := errors.AsType[*Error](err)
	if !ok {
		return connect.NewError(connect.CodeInternal, "internal preview error").WithCause(err)
	}
	ce := connect.NewError(pe.Code, pe.Message).WithCause(err)
	if pe.Reason != "" || len(pe.Params) > 0 {
		detail, derr := connectproto.NewErrorDetail(&v1.ErrorDetail{
			Reason:  pe.Reason,
			Message: pe.Message,
			Params:  pe.Params,
		})
		if derr == nil {
			ce = ce.WithDetail(detail)
		}
	}
	return ce
}
