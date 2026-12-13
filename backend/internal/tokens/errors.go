package tokens

import (
	"errors"
	"fmt"
)

// ErrorCode is the transport-independent status class for token broker errors.
type ErrorCode string

const (
	CodeInvalidArgument    ErrorCode = "invalid_argument"
	CodeNotFound           ErrorCode = "not_found"
	CodePermissionDenied   ErrorCode = "permission_denied"
	CodeFailedPrecondition ErrorCode = "failed_precondition"
	CodeUnavailable        ErrorCode = "unavailable"
)

// Canonical wire error reasons (contracts/errors.md, R1).
const (
	ReasonSecretsLocked     = "secrets_locked"
	ReasonFeishuUnreachable = "feishu_unreachable"
)

// Error is a domain error returned by the token broker. Error messages never include token text.
type Error struct {
	Code    ErrorCode
	Reason  string
	Message string
	Cause   error
}

func (e *Error) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("tokens: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("tokens: %s: %s", e.Code, e.Message)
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

// Sentinel errors for callers and tests.
var (
	ErrInvalidArgument      = &Error{Code: CodeInvalidArgument, Message: "invalid argument"}
	ErrTokenNotFound        = &Error{Code: CodeNotFound, Message: "token not found"}
	ErrSecretsLocked        = &Error{Code: CodeFailedPrecondition, Reason: ReasonSecretsLocked, Message: "secrets store is locked; admin keychain unlock required"}
	ErrFeishuReauthRequired = &Error{Code: CodeFailedPrecondition, Message: "Feishu user token refresh failed; member must sign in again"}
	ErrFeishuUnreachable    = &Error{Code: CodeUnavailable, Reason: ReasonFeishuUnreachable, Message: "Feishu token endpoint unreachable"}
	ErrGitHubReauthRequired = &Error{Code: CodeFailedPrecondition, Message: "GitHub user token expired or refresh failed"}
	ErrGitHubUnavailable    = &Error{Code: CodeUnavailable, Message: "GitHub token endpoint unreachable"}
	ErrPurposeNotAllowed    = &Error{Code: CodePermissionDenied, Message: "GitHub App is not allowed for this purpose"}
	ErrRepoNotAllowed       = &Error{Code: CodePermissionDenied, Message: "GitHub App is not allowed for this repository"}
)

func newError(base *Error, msg string, cause error) *Error {
	return &Error{
		Code:    base.Code,
		Reason:  base.Reason,
		Message: msg,
		Cause:   cause,
	}
}

// ReasonOf returns the canonical lower_snake wire reason when err wraps an *Error.
func ReasonOf(err error) string {
	var te *Error
	if errors.As(err, &te) {
		return te.Reason
	}
	return ""
}
