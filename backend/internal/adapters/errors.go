package adapters

import (
	"errors"
	"fmt"

	connect "connectrpc.com/connect/v2"
)

// Sentinel errors returned by adapters (Master Plan C5, contracts/errors.md).
var (
	ErrSteerUnsupported   = errors.New("adapters: steer unsupported")
	ErrBackendDown        = errors.New("adapters: backend down")
	ErrHermesStarting     = errors.New("adapters: hermes starting")
	ErrRateLimited        = errors.New("adapters: rate limited")
	ErrThreadBusyForSteer = errors.New("adapters: thread busy for steer")
	ErrProfileLimit       = errors.New("adapters: profile limit reached")
	ErrInvalidArgument    = errors.New("adapters: invalid argument")
	ErrSessionNotFound    = errors.New("adapters: session not found")
	ErrTurnNotFound       = errors.New("adapters: turn not found")
)

// Error wraps a canonical adapter error with Connect wire code and lower_snake reason
// (contracts/errors.md, R1). It satisfies api.WireError without importing internal/api.
type Error struct {
	Sentinel error
	Code     connect.Code
	Reason   string
	Message  string
	Cause    error
	ResetAt  *int64 // ms UTC, populated on quota / rate-limit errors when reported
}

// NewError constructs an adapter Error mapped to a canonical Connect code and reason.
func NewError(sentinel error, code connect.Code, reason, message string, cause error) *Error {
	return &Error{
		Sentinel: sentinel,
		Code:     code,
		Reason:   reason,
		Message:  message,
		Cause:    cause,
	}
}

func (e *Error) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("adapters (%s/%s): %s: %v", e.Code, e.Reason, e.Message, e.Cause)
	}
	if e.Reason != "" {
		return fmt.Sprintf("adapters (%s/%s): %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("adapters (%s): %s", e.Code, e.Message)
}

// Unwrap supports errors.Is against both Sentinel and Cause.
func (e *Error) Unwrap() []error {
	var out []error
	if e.Sentinel != nil {
		out = append(out, e.Sentinel)
	}
	if e.Cause != nil {
		out = append(out, e.Cause)
	}
	return out
}

// WireCode returns the canonical Connect error code (satisfies api.WireError).
func (e *Error) WireCode() connect.Code { return e.Code }

// WireReason returns the canonical lower_snake reason from contracts/errors.md (satisfies api.WireError).
func (e *Error) WireReason() string { return e.Reason }

// WireMessage returns the safe user-facing error message (satisfies api.WireError).
func (e *Error) WireMessage() string { return e.Message }
