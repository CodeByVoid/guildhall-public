package mcp

import (
	"context"
	"errors"
	"fmt"
	"strings"

	connect "connectrpc.com/connect/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
	"github.com/CodeByVoid/guildhall/backend/internal/turns"
)

// Canonical lower_snake error reasons emitted by MCP tool calls and auth checks
// (contracts/errors.md, R1, Master Plan Part 20 C6).
const (
	// Unauthenticated / token refusal reasons
	ReasonTokenExpired      = api.ReasonTokenExpired
	ReasonTurnEnded         = "turn_ended"
	ReasonMemberDeactivated = api.ReasonMemberDeactivated

	// Permission denied reasons
	ReasonRole                   = api.ReasonRole
	ReasonPrivateThread          = api.ReasonPrivateThread
	ReasonRedLine                = api.ReasonRedLine
	ReasonProfileDenied          = "policy:profile_denied"
	ReasonDevinfoPathNotAllowed  = api.ReasonDevinfoPathNotAllowed
	ReasonReleaseManagerRequired = api.ReasonReleaseManagerRequired

	// Aborted / conflict
	ReasonVersionConflict = api.ReasonVersionConflict

	// Failed precondition reasons
	ReasonKillSwitch                  = api.ReasonKillSwitch
	ReasonLockHeld                    = api.ReasonLockHeld
	ReasonStaleFencingToken           = api.ReasonStaleFencingToken
	ReasonUnrecordedCommit            = api.ReasonUnrecordedCommit
	ReasonSecretDetected              = api.ReasonSecretDetected
	ReasonSigningNotAllowed           = api.ReasonSigningNotAllowed
	ReasonSigningNotAllowedHere       = api.ReasonSigningNotAllowedHere
	ReasonSignoffRequired             = api.ReasonSignoffRequired
	ReasonDeveloperAccountUnconfirmed = api.ReasonDeveloperAccountUnconfirmed
	ReasonChannelDisabled             = api.ReasonChannelDisabled
	ReasonNoHeavyBuilder              = api.ReasonNoHeavyBuilder
	ReasonNoWindowsBuilder            = api.ReasonNoWindowsBuilder
	ReasonProviderNotImplemented      = api.ReasonProviderNotImplemented
	ReasonProfileLimit                = api.ReasonProfileLimit

	// Resource exhausted / unavailable / internal
	ReasonRateLimit         = api.ReasonRateLimit
	ReasonBodyTooLarge      = api.ReasonBodyTooLarge
	ReasonFeishuUnreachable = api.ReasonFeishuUnreachable
	ReasonInternal          = api.ReasonInternal
)

// Sentinel errors for callers inspecting with errors.Is.
var (
	ErrNonLoopbackAddress = errors.New("mcp: listen address must be loopback (127.0.0.1, ::1, or localhost)")
	ErrUnauthenticated    = errors.New("mcp: unauthenticated")
	ErrPermissionDenied   = errors.New("mcp: permission denied")
	ErrInvalidArgument    = errors.New("mcp: invalid argument")
	ErrNotFound           = errors.New("mcp: not found")
	ErrRateLimited        = errors.New("mcp: rate limit exceeded")
	ErrNotConfigured      = errors.New("mcp: backend port not configured")
)

// Error is a canonical MCP tool/protocol error implementing api.WireError with lower_snake reasons.
// Cause is retained for server-side logging only and is never exposed in wire responses.
type Error struct {
	Code    connect.Code
	Reason  string
	Rule    string
	Message string
	Details map[string]any
	Cause   error
}

var _ api.WireError = (*Error)(nil)

// Error implements error.
func (e *Error) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("mcp: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("mcp: %s: %s", e.Code, e.Message)
}

// Unwrap returns the underlying local-only cause.
func (e *Error) Unwrap() error { return e.Cause }

// WireCode returns the canonical Connect error code.
func (e *Error) WireCode() connect.Code { return e.Code }

// WireReason returns the canonical lower_snake reason.
func (e *Error) WireReason() string { return e.Reason }

// WireMessage returns the safe user/agent-visible error message.
func (e *Error) WireMessage() string { return e.Message }

// NewError creates a canonical MCP domain error.
func NewError(code connect.Code, reason, message string) *Error {
	return &Error{
		Code:    code,
		Reason:  reason,
		Message: message,
	}
}

// WithRule attaches the policy or profile rule identifier that produced the denial.
func (e *Error) WithRule(rule string) *Error {
	cp := *e
	cp.Rule = rule
	return &cp
}

// WithDetails attaches structured non-secret error metadata (e.g. schema_errors, platform, link).
func (e *Error) WithDetails(details map[string]any) *Error {
	cp := *e
	cp.Details = details
	return &cp
}

// WithCause attaches a local-only cause for diagnostics without exposing it on the wire.
func (e *Error) WithCause(err error) *Error {
	cp := *e
	cp.Cause = err
	return &cp
}

func errInvalidArg(msg string) *Error {
	return &Error{
		Code:    connect.CodeInvalidArgument,
		Message: msg,
		Cause:   ErrInvalidArgument,
	}
}

func errNotFound(msg string) *Error {
	return &Error{
		Code:    connect.CodeNotFound,
		Message: msg,
		Cause:   ErrNotFound,
	}
}

func errPermissionDenied(reason, rule, msg string) *Error {
	return &Error{
		Code:    connect.CodePermissionDenied,
		Reason:  reason,
		Rule:    rule,
		Message: msg,
		Cause:   ErrPermissionDenied,
	}
}

func errFailedPrecondition(reason, rule, msg string) *Error {
	return &Error{
		Code:    connect.CodeFailedPrecondition,
		Reason:  reason,
		Rule:    rule,
		Message: msg,
	}
}

func errUnauthenticated(reason, msg string, cause error) *Error {
	return &Error{
		Code:    connect.CodeUnauthenticated,
		Reason:  reason,
		Message: msg,
		Cause:   errors.Join(ErrUnauthenticated, cause),
	}
}

func errRateLimit(retryAfterMs int64, msg string) *Error {
	return &Error{
		Code:    connect.CodeResourceExhausted,
		Reason:  ReasonRateLimit,
		Rule:    "rate_limit",
		Message: msg,
		Details: map[string]any{"retry_after_ms": retryAfterMs},
		Cause:   ErrRateLimited,
	}
}

func errPortUnavailable(tool string) *Error {
	return &Error{
		Code:    connect.CodeUnavailable,
		Message: fmt.Sprintf("backend capability for tool %q is not configured", tool),
		Cause:   ErrNotConfigured,
	}
}

// FromError normalizes any Go error returned by a tool handler or downstream port into a safe
// canonical *Error without leaking raw internal/SQL/OS errors or credentials.
func FromError(err error) *Error {
	if err == nil {
		return nil
	}
	var me *Error
	if errors.As(err, &me) {
		return me
	}
	var pe *policy.Error
	if errors.As(err, &pe) {
		return &Error{
			Code:    mapPolicyCode(pe.Code),
			Reason:  pe.Reason,
			Message: scrubText(pe.Message),
			Cause:   err,
		}
	}
	var we api.WireError
	if errors.As(err, &we) {
		return &Error{
			Code:    we.WireCode(),
			Reason:  we.WireReason(),
			Message: scrubText(we.WireMessage()),
			Cause:   err,
		}
	}
	switch {
	case errors.Is(err, locks.ErrLockHeld):
		return errFailedPrecondition(ReasonLockHeld, "locks:held", "branch lock is held by another turn").WithCause(err)
	case errors.Is(err, locks.ErrStaleFencingToken):
		return errFailedPrecondition(ReasonStaleFencingToken, "locks:stale_fencing_token", "branch lock fencing token expired or was superseded").WithCause(err)
	case errors.Is(err, tokens.ErrFeishuReauthRequired), errors.Is(err, tokens.ErrTokenNotFound):
		return errUnauthenticated(ReasonTokenExpired, "Feishu session expired — please sign in again with Feishu", err)
	case errors.Is(err, tokens.ErrFeishuUnreachable):
		return NewError(connect.CodeUnavailable, ReasonFeishuUnreachable, "Feishu service is currently unreachable").WithCause(err)
	case errors.Is(err, tokens.ErrSecretsLocked):
		return errFailedPrecondition(api.ReasonSecretsLocked, "secrets:locked", "hub secrets store is locked; admin keychain unlock required").WithCause(err)
	case errors.Is(err, context.DeadlineExceeded):
		return NewError(connect.CodeDeadlineExceeded, "", "tool call timed out").WithCause(err)
	case errors.Is(err, context.Canceled):
		return NewError(connect.CodeCanceled, "", "tool call canceled").WithCause(err)
	}
	return NewError(connect.CodeInternal, ReasonInternal, "internal tool execution error").WithCause(err)
}

func mapPolicyCode(c policy.ErrorCode) connect.Code {
	switch c {
	case policy.CodePermissionDenied:
		return connect.CodePermissionDenied
	case policy.CodeInvalidArgument:
		return connect.CodeInvalidArgument
	case policy.CodeFailedPrecondition:
		return connect.CodeFailedPrecondition
	case policy.CodeResourceExhausted:
		return connect.CodeResourceExhausted
	case policy.CodeAborted:
		return connect.CodeAborted
	case policy.CodeNotFound:
		return connect.CodeNotFound
	default:
		return connect.CodePermissionDenied
	}
}

// classifyTokenVerifyError extracts the canonical refusal reason and safe message from a
// TokenVerifier.VerifyTurnToken failure (never leaking raw tokens).
func classifyTokenVerifyError(err error) (reason string, msg string) {
	if err == nil {
		return "", ""
	}
	low := strings.ToLower(err.Error())
	switch {
	case strings.Contains(low, "kill_switch"):
		return ReasonKillSwitch, "turn token revoked by kill switch"
	case strings.Contains(low, "member_deactivated") || strings.Contains(low, "no longer active"):
		return ReasonMemberDeactivated, "turn actor is no longer active"
	case strings.Contains(low, "turn_ended") || strings.Contains(low, "ended") || strings.Contains(low, "stopped"):
		return ReasonTurnEnded, "turn token is no longer valid because the turn has ended"
	case strings.Contains(low, "expired"):
		return ReasonTokenExpired, "turn token has expired"
	case errors.Is(err, turns.ErrTokenRevoked):
		return ReasonTurnEnded, "turn token has been revoked"
	case strings.Contains(low, "missing"):
		return ReasonTokenExpired, "missing bearer token"
	default:
		return ReasonTokenExpired, "invalid or unknown turn token"
	}
}
