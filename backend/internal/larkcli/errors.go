package larkcli

import (
	"errors"
	"fmt"
	"time"

	connect "connectrpc.com/connect/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
)

// Canonical wire error reasons from contracts/errors.md and Master Plan C25.
const (
	ReasonFeishuUnreachable = "feishu_unreachable"
	ReasonDomainUnsupported = "feishu_domain_unsupported"
	ReasonRateLimit         = "rate_limit"
)

// Sentinel errors returned by package larkcli.
var (
	ErrCommandNotAllowed    = errors.New("larkcli: command not allowed")
	ErrInvalidArgument      = errors.New("larkcli: invalid argument")
	ErrForbiddenFlag        = errors.New("larkcli: forbidden credential flag in argv")
	ErrShellMetacharacter   = errors.New("larkcli: disallowed shell metacharacter in argument")
	ErrIdentityMismatch     = errors.New("larkcli: identity mode not allowed for command")
	ErrUserTokenUnavailable = errors.New("larkcli: member Feishu user token unavailable; sign in to Feishu again")
	ErrBotTokenUnavailable  = errors.New("larkcli: Feishu bot tenant token unavailable")
	ErrDomainUnsupported    = errors.New("larkcli: domain unsupported (only China tenant feishu.cn is allowed)")
	ErrRateLimited          = errors.New("larkcli: Feishu rate limited")
	ErrTimeout              = errors.New("larkcli: command timed out")
	ErrInvalidOutput        = errors.New("larkcli: invalid JSON stdout")
	ErrUnreachable          = errors.New("larkcli: Feishu unreachable")
	ErrCLIError             = errors.New("larkcli: command failed")
)

// Error is a structured error produced by larkcli. It implements internal/api.WireError
// structurally without importing internal/api, and guarantees that secret values never appear in
// Message, Stderr, or Error().
type Error struct {
	Code       connect.Code
	Reason     string
	Message    string
	Command    string
	HTTPStatus int
	FeishuCode int
	ExitCode   int
	RetryAfter time.Duration
	Retryable  bool // true when proven safe to retry (e.g. HTTP 429 / Feishu rate-limit code)
	Uncertain  bool // true when outcome on remote is unknown (timeout / killed / unidempotent 5xx)
	Sentinel   error
	Cause      error
}

func (e *Error) Error() string {
	msg := feishu.FilterText(e.Message)
	if e.Command != "" {
		return fmt.Sprintf("larkcli [%s]: %s", e.Command, msg)
	}
	return fmt.Sprintf("larkcli: %s", msg)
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

func newError(code connect.Code, reason string, sentinel error, cmd, msg string, cause error) *Error {
	return &Error{
		Code:     code,
		Reason:   reason,
		Message:  msg,
		Command:  cmd,
		Sentinel: sentinel,
		Cause:    cause,
	}
}
