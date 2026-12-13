package ledger

import (
	"errors"
	"fmt"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
)

// Canonical wire error reasons from contracts/errors.md (all lower_snake, R1).
const (
	ReasonTokenExpired   = "token_expired"
	ReasonReauthRequired = "reauth_required"
	ReasonRole           = "role"
	ReasonSuperAdminOnly = "super_admin_only"
	ReasonKillSwitch     = "kill_switch"
	ReasonBudgetCap      = "budget_cap"
)

// Error is a canonical domain error returned by internal/ledger.
// It implements api.WireError structurally and maps cleanly via ToConnectError.
type Error struct {
	Code    connect.Code
	Reason  string
	Message string
	Params  map[string]string
	Cause   error
}

func (e *Error) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("ledger: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("ledger: %s: %s", e.Code, e.Message)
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
	ErrUnauthenticated = &Error{Code: connect.CodeUnauthenticated, Reason: ReasonTokenExpired, Message: "authentication required"}
	ErrReauthRequired  = &Error{Code: connect.CodeUnauthenticated, Reason: ReasonReauthRequired, Message: "re-authentication required"}
	ErrRoleDenied      = &Error{Code: connect.CodePermissionDenied, Reason: ReasonRole, Message: "role does not allow this action"}
	ErrSuperAdminOnly  = &Error{Code: connect.CodePermissionDenied, Reason: ReasonSuperAdminOnly, Message: "action requires super_admin"}
	ErrInvalidArgument = &Error{Code: connect.CodeInvalidArgument, Message: "invalid argument"}
	ErrNotFound        = &Error{Code: connect.CodeNotFound, Message: "not found"}
	ErrKillSwitch      = &Error{Code: connect.CodeFailedPrecondition, Reason: ReasonKillSwitch, Message: "kill switch blocks this action"}
	ErrBudgetCap       = &Error{Code: connect.CodeResourceExhausted, Reason: ReasonBudgetCap, Message: "budget cap reached"}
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

// ReasonOf extracts the canonical wire reason from err when it wraps a *ledger.Error,
// *settings.Error, or *identity.Error.
func ReasonOf(err error) string {
	var le *Error
	if errors.As(err, &le) {
		return le.Reason
	}
	if r := settings.ReasonOf(err); r != "" {
		return r
	}
	return identity.ReasonOf(err)
}

// ToConnectError converts a domain error into a *connect.Error carrying a canonical
// guildhall.v1.ErrorDetail (contracts/errors.md, R1).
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
