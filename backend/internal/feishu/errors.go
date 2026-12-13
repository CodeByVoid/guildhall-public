package feishu

import (
	"errors"
	"fmt"
	"time"

	connect "connectrpc.com/connect/v2"
)

// Canonical wire error reasons from contracts/errors.md and Master Plan C25.
const (
	ReasonFeishuUnreachable = "feishu_unreachable"
	ReasonDomainUnsupported = "feishu_domain_unsupported"
)

// Sentinel errors returned by package feishu.
var (
	ErrInvalidArgument      = errors.New("feishu: invalid argument")
	ErrFeishuUnreachable    = errors.New("feishu: unreachable")
	ErrRateLimited          = errors.New("feishu: rate limited")
	ErrUnauthorized         = errors.New("feishu: unauthorized")
	ErrDomainUnsupported    = errors.New("feishu: domain unsupported (only China tenant feishu.cn is allowed in strict mode)")
	ErrNotFound             = errors.New("feishu: not found")
	ErrCallbackUnauthorized = errors.New("feishu: member not authorized for card action")
	ErrInvalidSignature     = errors.New("feishu: invalid callback token or signature")
	ErrPrivateThread        = errors.New("feishu: private threads cannot be mirrored or relayed to Feishu")
	ErrInviteResendTooSoon  = errors.New("feishu: invite resend interval has not elapsed")
	ErrApprovalNotFound     = errors.New("feishu: approval record not found")
	ErrNoApprovers          = errors.New("feishu: no approvers configured for required role")
	ErrClosed               = errors.New("feishu: connector closed")
)

// Error is a structured domain error implementing internal/api.WireError structurally without
// importing internal/api. Secret values MUST never appear in Message or Cause.
type Error struct {
	Code       connect.Code
	Reason     string
	Message    string
	RetryAfter time.Duration
	Sentinel   error
	Cause      error
}

func newError(code connect.Code, reason string, sentinel error, msg string, cause error) *Error {
	return &Error{
		Code:     code,
		Reason:   reason,
		Message:  msg,
		Sentinel: sentinel,
		Cause:    cause,
	}
}

func (e *Error) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("feishu: %s: %v", e.Message, e.Cause)
	}
	return fmt.Sprintf("feishu: %s", e.Message)
}

func (e *Error) Unwrap() error {
	if e.Sentinel != nil && e.Cause != nil {
		return errors.Join(e.Sentinel, e.Cause)
	}
	if e.Sentinel != nil {
		return e.Sentinel
	}
	return e.Cause
}

// WireCode satisfies internal/api.WireError.
func (e *Error) WireCode() connect.Code { return e.Code }

// WireReason satisfies internal/api.WireError.
func (e *Error) WireReason() string { return e.Reason }

// WireMessage satisfies internal/api.WireError.
func (e *Error) WireMessage() string { return e.Message }

func errUnreachable(msg string, cause error) *Error {
	return newError(connect.CodeUnavailable, ReasonFeishuUnreachable, ErrFeishuUnreachable, msg, cause)
}

func errInvalidArg(msg string) *Error {
	return newError(connect.CodeInvalidArgument, "", ErrInvalidArgument, msg, nil)
}

func errDomainUnsupported(host string) *Error {
	return newError(connect.CodeFailedPrecondition, ReasonDomainUnsupported, ErrDomainUnsupported,
		fmt.Sprintf("feishu domain %q is not supported; configure the China tenant https://open.feishu.cn", host), nil)
}
