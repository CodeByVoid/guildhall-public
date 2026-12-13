package library

import (
	"errors"
	"fmt"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
)

// Canonical wire error reasons from contracts/errors.md (all lower_snake, R1).
const (
	ReasonTokenExpired      = "token_expired"
	ReasonRole              = "role"
	ReasonPrivateThread     = "private_thread"
	ReasonMemberDeactivated = "member_deactivated"
	ReasonVersionConflict   = "version_conflict"
)

// Error is a domain error carrying a canonical Connect code and lower_snake reason.
// Implements api.WireError structurally.
type Error struct {
	Code    connect.Code
	Reason  string
	Tag     string
	Message string
	Params  map[string]string
	Cause   error
}

func (e *Error) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("library: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("library: %s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error          { return e.Cause }
func (e *Error) WireCode() connect.Code { return e.Code }
func (e *Error) WireReason() string     { return e.Reason }
func (e *Error) WireMessage() string    { return e.Message }

func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	if !ok {
		return false
	}
	if e.Code != t.Code || e.Reason != t.Reason {
		return false
	}
	if t.Tag != "" {
		return e.Tag == t.Tag
	}
	return true
}

// Sentinel errors for callers and tests.
var (
	ErrUnauthenticated   = &Error{Code: connect.CodeUnauthenticated, Reason: ReasonTokenExpired, Message: "authentication required"}
	ErrRoleDenied        = &Error{Code: connect.CodePermissionDenied, Reason: ReasonRole, Message: "role does not allow this action"}
	ErrPrivateThread     = &Error{Code: connect.CodePermissionDenied, Reason: ReasonPrivateThread, Message: "private thread prompts are accessible only to their creator"}
	ErrMemberDeactivated = &Error{Code: connect.CodePermissionDenied, Reason: ReasonMemberDeactivated, Message: "member is deactivated"}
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
		Tag:     base.Tag,
		Message: msg,
		Cause:   cause,
	}
}

func policyDecisionToError(dec policy.Decision) error {
	if dec.Allowed {
		return nil
	}
	switch dec.Reason {
	case policy.ReasonMemberDeactivated:
		return newError(ErrMemberDeactivated, dec.Message, nil)
	case policy.ReasonPrivateThread:
		return newError(ErrPrivateThread, dec.Message, nil)
	default:
		if dec.Code == policy.CodeInvalidArgument {
			return newError(ErrInvalidArgument, dec.Message, nil)
		}
		return newError(ErrRoleDenied, dec.Message, nil)
	}
}

// ReasonOf returns the canonical wire reason if err wraps a *library.Error or *identity.Error.
func ReasonOf(err error) string {
	var le *Error
	if errors.As(err, &le) {
		return le.Reason
	}
	return identity.ReasonOf(err)
}

// ToConnectError converts a domain error into a *connect.Error carrying guildhall.v1.ErrorDetail.
func ToConnectError(err error) *connect.Error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	var le *Error
	if errors.As(err, &le) {
		out := connect.NewError(le.Code, le.Message)
		if le.Cause != nil {
			out = out.WithCause(le.Cause)
		}
		if le.Reason != "" || len(le.Params) > 0 {
			det := &v1.ErrorDetail{
				Reason:  le.Reason,
				Message: le.Message,
				Params:  le.Params,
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
