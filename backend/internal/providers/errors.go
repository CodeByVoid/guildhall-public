package providers

import (
	"errors"
	"fmt"
)

// ErrorCode is the transport-independent status class mapped to Connect codes by ToConnectError.
type ErrorCode string

const (
	CodeUnauthenticated    ErrorCode = "unauthenticated"
	CodePermissionDenied   ErrorCode = "permission_denied"
	CodeInvalidArgument    ErrorCode = "invalid_argument"
	CodeNotFound           ErrorCode = "not_found"
	CodeAlreadyExists      ErrorCode = "already_exists"
	CodeAborted            ErrorCode = "aborted"
	CodeFailedPrecondition ErrorCode = "failed_precondition"
	CodeResourceExhausted  ErrorCode = "resource_exhausted"
	CodeUnavailable        ErrorCode = "unavailable"
	CodeInternal           ErrorCode = "internal"
)

// Canonical wire error reasons from contracts/errors.md (all lower_snake, R1).
const (
	ReasonTokenExpired      = "token_expired"
	ReasonRole              = "role"
	ReasonSecretRequired    = "secret_required"
	ReasonVersionConflict   = "version_conflict"
	ReasonTermsCheckMissing = "terms_check_missing"
	ReasonSecretsLocked     = "secrets_locked"
	ReasonTestRunning       = "test_running"
	ReasonBudgetCap         = "budget_cap"
	ReasonQuota             = "quota"
)

// Error is a domain error carrying a canonical wire code and lower_snake reason.
// Messages and Params must never contain secret values.
type Error struct {
	Code              ErrorCode
	Reason            string
	Message           string
	Params            map[string]string
	CurrentEntity     []byte
	CurrentEntityType string
	Cause             error
}

func (e *Error) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("providers: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("providers: %s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error { return e.Cause }

// Is matches another *Error when Code and Reason agree so errors.Is works on sentinels.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	if !ok {
		return false
	}
	return e.Code == t.Code && e.Reason == t.Reason
}

// Sentinel errors for callers and tests.
var (
	ErrUnauthenticated   = &Error{Code: CodeUnauthenticated, Reason: ReasonTokenExpired, Message: "authentication required"}
	ErrRoleDenied        = &Error{Code: CodePermissionDenied, Reason: ReasonRole, Message: "admin role required"}
	ErrInvalidArgument   = &Error{Code: CodeInvalidArgument, Message: "invalid argument"}
	ErrSecretRequired    = &Error{Code: CodeInvalidArgument, Reason: ReasonSecretRequired, Message: "secret value is required"}
	ErrNotFound          = &Error{Code: CodeNotFound, Message: "not found"}
	ErrVersionConflict   = &Error{Code: CodeAborted, Reason: ReasonVersionConflict, Message: "expected_version does not match current version"}
	ErrTermsCheckMissing = &Error{Code: CodeFailedPrecondition, Reason: ReasonTermsCheckMissing, Message: "vendor terms check is required for subscription accounts in multi-member projects"}
	ErrSecretsLocked     = &Error{Code: CodeFailedPrecondition, Reason: ReasonSecretsLocked, Message: "secrets store is locked; admin keychain unlock required"}
	ErrTestRunning       = &Error{Code: CodeFailedPrecondition, Reason: ReasonTestRunning, Message: "a test is already running for this provider account"}
	ErrBudgetCap         = &Error{Code: CodeResourceExhausted, Reason: ReasonBudgetCap, Message: "budget cap reached"}
	ErrQuotaExhausted    = &Error{Code: CodeResourceExhausted, Reason: ReasonQuota, Message: "provider quota exhausted"}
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
	var pe *Error
	if errors.As(err, &pe) {
		return pe.Reason
	}
	return ""
}
