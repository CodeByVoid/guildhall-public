package secrets

import (
	"errors"
	"fmt"
)

// ErrorCode is the transport-independent status class mapped to Connect codes by RPC handlers.
type ErrorCode string

const (
	CodeInvalidArgument    ErrorCode = "invalid_argument"
	CodeNotFound           ErrorCode = "not_found"
	CodeFailedPrecondition ErrorCode = "failed_precondition"
	CodeInternal           ErrorCode = "internal"
)

// Canonical wire error reasons (contracts/errors.md, R1).
const (
	ReasonSecretsLocked  = "secrets_locked"
	ReasonSecretRequired = "secret_required"
)

// Error is a domain error carrying a canonical code and lower_snake reason.
// Error messages never contain secret values.
type Error struct {
	Code    ErrorCode
	Reason  string
	Message string
	Cause   error
}

func (e *Error) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("secrets: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("secrets: %s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error { return e.Cause }

// Is matches another *Error when Code and Reason agree so errors.Is works against sentinel errors.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	if !ok {
		return false
	}
	return e.Code == t.Code && e.Reason == t.Reason
}

// Sentinel errors for callers and tests (use errors.Is).
var (
	// ErrLocked indicates the secrets store is in degraded "secrets locked" mode (Dev Plan §16.5).
	ErrLocked = &Error{
		Code:    CodeFailedPrecondition,
		Reason:  ReasonSecretsLocked,
		Message: "secrets store is locked; admin keychain unlock required",
	}
	// ErrNotFound indicates no encrypted secret file exists for the given secret_ref.
	ErrNotFound = &Error{
		Code:    CodeNotFound,
		Message: "secret not found",
	}
	// ErrInvalidRef indicates a malformed or unsafe secret_ref path.
	ErrInvalidRef = &Error{
		Code:    CodeInvalidArgument,
		Message: "invalid secret_ref",
	}
	// ErrSecretRequired indicates a required secret value was empty.
	ErrSecretRequired = &Error{
		Code:    CodeInvalidArgument,
		Reason:  ReasonSecretRequired,
		Message: "secret value is required",
	}
	// ErrInvalidMasterKey indicates the loaded master key does not meet the 32-byte requirement.
	ErrInvalidMasterKey = &Error{
		Code:    CodeFailedPrecondition,
		Message: "invalid master key",
	}
	// ErrDecryptFailed indicates authenticated decryption or envelope integrity verification failed.
	ErrDecryptFailed = &Error{
		Code:    CodeFailedPrecondition,
		Message: "secret decryption failed",
	}
	// ErrKeychainLocked indicates the keychain is locked or unreachable and cannot supply the master key.
	ErrKeychainLocked = errors.New("secrets: keychain locked or unavailable")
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
	var se *Error
	if errors.As(err, &se) {
		return se.Reason
	}
	return ""
}
