package turns

import (
	"errors"
	"fmt"

	connect "connectrpc.com/connect/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/api"
)

// Sentinel errors returned by turns components.
var (
	ErrTurnNotFound     = errors.New("turns: turn not found")
	ErrThreadNotFound   = errors.New("turns: thread not found")
	ErrAdapterNotFound  = errors.New("turns: backend adapter not registered")
	ErrTokenInvalid     = errors.New("turns: invalid turn token")
	ErrTokenRevoked     = errors.New("turns: turn token revoked or expired")
	ErrSchedulerClosed  = errors.New("turns: scheduler closed")
	ErrInvalidArgument  = errors.New("turns: invalid argument")
	ErrBudgetCapReached = errors.New("turns: budget cap reached")
)

// Error is a canonical domain error implementing api.WireError with lower_snake reasons listed in
// contracts/errors.md (R1).
type Error struct {
	Code    connect.Code
	Reason  string
	Message string
	Cause   error
}

var _ api.WireError = (*Error)(nil)

func (e *Error) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("turns: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("turns: %s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error          { return e.Cause }
func (e *Error) WireCode() connect.Code { return e.Code }
func (e *Error) WireReason() string     { return e.Reason }
func (e *Error) WireMessage() string    { return e.Message }

func errUnauthenticatedToken(cause error, msg string) *Error {
	return &Error{
		Code:    connect.CodeUnauthenticated,
		Reason:  api.ReasonTokenExpired,
		Message: msg,
		Cause:   cause,
	}
}

func errInvalidArg(msg string) *Error {
	return &Error{
		Code:    connect.CodeInvalidArgument,
		Message: msg,
		Cause:   ErrInvalidArgument,
	}
}
